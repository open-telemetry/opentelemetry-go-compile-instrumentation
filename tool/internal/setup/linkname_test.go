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
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/packages"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/internal/ast"
	"go.opentelemetry.io/otelc/tool/internal/pkgload"
	"go.opentelemetry.io/otelc/tool/internal/rule"
	toolruntime "go.opentelemetry.io/otelc/tool/internal/runtime"
)

func TestFindStructSyntaxFile(t *testing.T) {
	fset := token.NewFileSet()
	path := filepath.Join("src", "hooks", "config.go")
	file, err := parser.ParseFile(fset, path, "package hooks", 0)
	require.NoError(t, err)
	pkg := &packages.Package{Fset: fset, Syntax: []*goast.File{file}}

	for _, tc := range []struct {
		name string
		path string
		want *goast.File
	}{
		{name: "exact path", path: path, want: file},
		{name: "basename match", path: filepath.Join("other", "config.go"), want: file},
		{name: "no match", path: filepath.Join("other", "missing.go")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Same(t, tc.want, findStructSyntaxFile(pkg, tc.path))
		})
	}
}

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

// setupLinknameFixture writes a test module whose hooks package imports
// net/http and context. Use it when a test needs hook signatures that name
// those packages.
func setupLinknameFixture(t *testing.T) linknameFixture {
	t.Helper()
	return setupLinknameFixtureWith(t, false)
}

// setupLeanLinknameFixture writes the same test module with a hooks package
// that imports only io. Each linkname validation call type-checks the module,
// and loading net/http dominates that cost. Tests that do not need the
// net/http hook signatures are about three times faster with this fixture.
func setupLeanLinknameFixture(t *testing.T) linknameFixture {
	t.Helper()
	return setupLinknameFixtureWith(t, true)
}

func setupLinknameFixtureWith(t *testing.T, lean bool) linknameFixture {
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

	if lean {
		writeFile(t, filepath.Join(modDir, "hooks", "hooks.go"), `package hooks

import "io"

const ConstVal = 1

type GenericBox[T any] struct {
	V T
}

type Config struct {
	Name string
}

var SharedVar int

var HookVarFunc = func(int) {}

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
	} else {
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
	}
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
			linknameTargetEnv{byPath: map[string]*packages.Package{}},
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
		_, err = badCmdLineSp.loadTestHostSyntax(cancelledCtx, []linknameHostKey{hostKey})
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

func TestValidateAddFileLinknames_RuleAddedSymbols(t *testing.T) {
	t.Parallel()

	t.Run("internal runtime GLS symbols", func(t *testing.T) {
		f := setupLinknameFixture(t)
		writeFile(t, filepath.Join(f.rulesDir, "gls_pull.go"), `//go:build ignore

package ignored

import _ "unsafe"

//go:linkname hooksSuppressed runtime.HooksSuppressed
func hooksSuppressed() bool

//go:linkname suppressHooks runtime.SuppressHooks
func suppressHooks()

//go:linkname unsuppressHooks runtime.UnsuppressHooks
func unsuppressHooks()
`)
		appRS := rule.NewInstRuleSet("example.com/linktest/app")
		appRS.PackageName = "app"
		appRS.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Name: "gls_pull_rule", Target: rule.NewTarget("**")},
			File:         "gls_pull.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})
		runtimeRS := toolruntime.BuildRuleSet("", "")

		sp := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", f.modDir}}
		require.NoError(t, sp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{appRS, runtimeRS}, nil))

		err := sp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{appRS}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), `target symbol "HooksSuppressed" not found`)

		writeFile(t, filepath.Join(f.rulesDir, "gls_unmarked_pull.go"), `//go:build ignore

package ignored

import _ "unsafe"

//go:linkname getTraceCtx runtime.GetTraceContextFromGLS
func getTraceCtx() any
`)
		unmarkedRS := rule.NewInstRuleSet("example.com/linktest/app")
		unmarkedRS.PackageName = "app"
		unmarkedRS.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Name: "gls_unmarked_pull_rule", Target: rule.NewTarget("**")},
			File:         "gls_unmarked_pull.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})
		err = sp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{unmarkedRS, runtimeRS}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), `target symbol "GetTraceContextFromGLS" not found`)
	})

	t.Run("struct field accessors", func(t *testing.T) {
		f := setupLinknameFixture(t)
		writeFile(t, filepath.Join(f.rulesDir, "accessor_pull.go"), `//go:build ignore

package ignored

import (
	"example.com/linktest/hooks"
	_ "unsafe"
)

//go:linkname getTrace example.com/linktest/hooks.otelcGet_Config_otelTrace
func getTrace(*hooks.Config) string

//go:linkname setTrace example.com/linktest/hooks.otelcSet_Config_otelTrace
func setTrace(*hooks.Config, string)
`)
		appRS := rule.NewInstRuleSet("example.com/linktest/app")
		appRS.PackageName = "app"
		appRS.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Name: "accessor_pull_rule", Target: rule.NewTarget("**")},
			File:         "accessor_pull.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})

		hooksRS := rule.NewInstRuleSet("example.com/linktest/hooks")
		hooksRS.PackageName = "hooks"
		hooksRS.AddStructRule(filepath.Join(f.modDir, "hooks", "hooks.go"), &rule.InstStructRule{
			InstBaseRule: rule.InstBaseRule{
				Name:   "add_config_field",
				Target: rule.NewTarget("example.com/linktest/hooks"),
			},
			Struct: rule.NewStructSelector("Config"),
			NewField: []*rule.InstStructField{
				{Name: "otelTrace", Type: "string", Accessors: true},
				{Name: "internalOnly", Type: "int", Accessors: false},
			},
		})

		sp := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", f.modDir}}
		require.NoError(t, sp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{appRS, hooksRS}, nil))

		writeFile(t, filepath.Join(f.rulesDir, "accessor_disabled_pull.go"), `//go:build ignore

package ignored

import (
	"example.com/linktest/hooks"
	_ "unsafe"
)

//go:linkname getInternal example.com/linktest/hooks.otelcGet_Config_internalOnly
func getInternal(*hooks.Config) int
`)
		disabledRS := rule.NewInstRuleSet("example.com/linktest/app")
		disabledRS.PackageName = "app"
		disabledRS.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Name: "disabled_accessor_pull", Target: rule.NewTarget("**")},
			File:         "accessor_disabled_pull.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})
		err := sp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{disabledRS, hooksRS}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), `target symbol "otelcGet_Config_internalOnly" not found`)
	})

	t.Run("struct pattern accessors register non-generic matched structs only", func(t *testing.T) {
		t.Parallel()
		f := setupLeanLinknameFixture(t)
		patternFile := filepath.Join(f.modDir, "hooks", "pattern_structs.go")
		writeFile(t, patternFile, `package hooks

type Conn struct {
	Addr string
}

type hidden struct {
	id int
}

type Box[T any] struct {
	V T
}
`)
		hooksRS := rule.NewInstRuleSet("example.com/linktest/hooks")
		hooksRS.PackageName = "hooks"
		hooksRS.AddStructRule(patternFile, &rule.InstStructRule{
			InstBaseRule: rule.InstBaseRule{
				Name:   "tag_exported_structs",
				Target: rule.NewTarget("example.com/linktest/hooks"),
			},
			Struct: rule.StructSelector{Exported: new(true)},
			NewField: []*rule.InstStructField{
				{Name: "otelState", Type: "any", Accessors: true},
			},
		})

		sp := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", f.modDir}}

		added, err := sp.collectRuleAddedSymbols([]*rule.InstRuleSet{hooksRS})
		require.NoError(t, err)
		assert.True(t, added.allows("example.com/linktest/hooks", "", "otelcGet_Conn_otelState", true))
		assert.True(t, added.allows("example.com/linktest/hooks", "", "otelcSet_Conn_otelState", true))
		assert.False(t, added.allows("example.com/linktest/hooks", "", "otelcGet_hidden_otelState", false))
		assert.False(t, added.allows("example.com/linktest/hooks", "", "otelcGet_Box_otelState", false))

		writeFile(t, filepath.Join(f.rulesDir, "pattern_conn_pull.go"), `//go:build ignore

package ignored

import (
	"example.com/linktest/hooks"
	_ "unsafe"
)

//go:linkname getConnState example.com/linktest/hooks.otelcGet_Conn_otelState
func getConnState(*hooks.Conn) any

//go:linkname setConnState example.com/linktest/hooks.otelcSet_Conn_otelState
func setConnState(*hooks.Conn, any)
`)
		connRS := rule.NewInstRuleSet("example.com/linktest/app")
		connRS.PackageName = "app"
		connRS.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Name: "pattern_conn_pull", Target: rule.NewTarget("**")},
			File:         "pattern_conn_pull.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})
		require.NoError(t, sp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{connRS, hooksRS}, nil))

		for _, tc := range []struct {
			fileName string
			target   string
			content  string
		}{
			{
				fileName: "pattern_hidden_pull.go",
				target:   "otelcGet_hidden_otelState",
				content: `//go:build ignore

package ignored

import _ "unsafe"

//go:linkname getHidden example.com/linktest/hooks.otelcGet_hidden_otelState
func getHidden(any) any
`,
			},
			{
				fileName: "pattern_box_pull.go",
				target:   "otelcGet_Box_otelState",
				content: `//go:build ignore

package ignored

import _ "unsafe"

//go:linkname getBox example.com/linktest/hooks.otelcGet_Box_otelState
func getBox(any) any
`,
			},
		} {
			writeFile(t, filepath.Join(f.rulesDir, tc.fileName), tc.content)
			rejectRS := rule.NewInstRuleSet("example.com/linktest/app")
			rejectRS.PackageName = "app"
			rejectRS.AddFileRule(&rule.InstFileRule{
				InstBaseRule: rule.InstBaseRule{Name: "reject_" + tc.target, Target: rule.NewTarget("**")},
				File:         tc.fileName,
				Path:         "example.com/linktest/rules",
				ResolvedPath: f.rulesDir,
			})
			rejectErr := sp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{rejectRS, hooksRS}, nil)
			require.Error(t, rejectErr)
			assert.Contains(t, rejectErr.Error(), `target symbol "`+tc.target+`" not found`)
		}
	})

	t.Run("pattern struct accessor symbols filtered by implements", func(t *testing.T) {
		t.Parallel()
		f := setupLeanLinknameFixture(t)
		implFile := filepath.Join(f.modDir, "hooks", "implements_structs.go")
		writeFile(t, implFile, `package hooks

import "io"

var _ io.Closer = (*PtrCloser)(nil)

type ValCloser struct{}

func (ValCloser) Close() error { return nil }

type PtrCloser struct{}

func (*PtrCloser) Close() error { return nil }

type Plain struct{}

type hiddenCloser struct{}

func (hiddenCloser) Close() error { return nil }
`)
		hooksRS := rule.NewInstRuleSet("example.com/linktest/hooks")
		hooksRS.PackageName = "hooks"
		hooksRS.AddStructRule(implFile, &rule.InstStructRule{
			InstBaseRule: rule.InstBaseRule{
				Name:   "tag_exported_closers",
				Target: rule.NewTarget("example.com/linktest/hooks"),
			},
			Struct: rule.StructSelector{Exported: new(true), Implements: "io.Closer"},
			NewField: []*rule.InstStructField{
				{Name: "otelState", Type: "any", Accessors: true},
			},
		})
		sp := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", f.modDir}}

		t.Run("allows value-receiver and pointer-receiver structs implementing io.Closer", func(t *testing.T) {
			writeFile(t, filepath.Join(f.rulesDir, "impl_closers_pull.go"), `//go:build ignore

package ignored

import (
	"example.com/linktest/hooks"
	_ "unsafe"
)

//go:linkname getValCloser example.com/linktest/hooks.otelcGet_ValCloser_otelState
func getValCloser(*hooks.ValCloser) any

//go:linkname setValCloser example.com/linktest/hooks.otelcSet_ValCloser_otelState
func setValCloser(*hooks.ValCloser, any)

//go:linkname getPtrCloser example.com/linktest/hooks.otelcGet_PtrCloser_otelState
func getPtrCloser(*hooks.PtrCloser) any

//go:linkname setPtrCloser example.com/linktest/hooks.otelcSet_PtrCloser_otelState
func setPtrCloser(*hooks.PtrCloser, any)
`)
			pullRS := rule.NewInstRuleSet("example.com/linktest/app")
			pullRS.PackageName = "app"
			pullRS.AddFileRule(&rule.InstFileRule{
				InstBaseRule: rule.InstBaseRule{Name: "impl_closers_pull", Target: rule.NewTarget("**")},
				File:         "impl_closers_pull.go",
				Path:         "example.com/linktest/rules",
				ResolvedPath: f.rulesDir,
			})
			require.NoError(t, sp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{pullRS, hooksRS}, nil))
		})

		t.Run("rejects exported struct not implementing io.Closer", func(t *testing.T) {
			writeFile(t, filepath.Join(f.rulesDir, "impl_plain_pull.go"), `//go:build ignore

package ignored

import (
	"example.com/linktest/hooks"
	_ "unsafe"
)

//go:linkname getPlain example.com/linktest/hooks.otelcGet_Plain_otelState
func getPlain(*hooks.Plain) any
`)
			pullRS := rule.NewInstRuleSet("example.com/linktest/app")
			pullRS.PackageName = "app"
			pullRS.AddFileRule(&rule.InstFileRule{
				InstBaseRule: rule.InstBaseRule{Name: "impl_plain_pull", Target: rule.NewTarget("**")},
				File:         "impl_plain_pull.go",
				Path:         "example.com/linktest/rules",
				ResolvedPath: f.rulesDir,
			})
			err := sp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{pullRS, hooksRS}, nil)
			require.ErrorContains(t, err, `target symbol "otelcGet_Plain_otelState" not found`)
		})

		t.Run("rejects unexported struct even when implementing io.Closer", func(t *testing.T) {
			writeFile(t, filepath.Join(f.rulesDir, "impl_hidden_pull.go"), `//go:build ignore

package ignored

import _ "unsafe"

//go:linkname getHiddenCloser example.com/linktest/hooks.otelcGet_hiddenCloser_otelState
func getHiddenCloser(any) any
`)
			pullRS := rule.NewInstRuleSet("example.com/linktest/app")
			pullRS.PackageName = "app"
			pullRS.AddFileRule(&rule.InstFileRule{
				InstBaseRule: rule.InstBaseRule{Name: "impl_hidden_pull", Target: rule.NewTarget("**")},
				File:         "impl_hidden_pull.go",
				Path:         "example.com/linktest/rules",
				ResolvedPath: f.rulesDir,
			})
			err := sp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{pullRS, hooksRS}, nil)
			require.ErrorContains(t, err, `target symbol "otelcGet_hiddenCloser_otelState" not found`)
		})

		t.Run("does not match interface from indirect-only import", func(t *testing.T) {
			t.Parallel()
			fInd := setupLeanLinknameFixture(t)
			writeFile(t, filepath.Join(fInd.modDir, "ifacepkg", "iface.go"), `package ifacepkg

type Pinger interface {
	Ping() error
}
`)
			writeFile(t, filepath.Join(fInd.modDir, "mid", "mid.go"), `package mid

import "example.com/linktest/ifacepkg"

type Dummy struct{}

func (*Dummy) Ping() error { return nil }

func Touch() {
	var _ ifacepkg.Pinger = (*Dummy)(nil)
}
`)
			indFile := filepath.Join(fInd.modDir, "hooks", "indirect.go")
			writeFile(t, indFile, `package hooks

import _ "example.com/linktest/mid"

type IndirectPinger struct{}

func (*IndirectPinger) Ping() error { return nil }
`)
			writeFile(t, filepath.Join(fInd.rulesDir, "pull_indirect.go"), `//go:build ignore

package ignored

import (
	"example.com/linktest/hooks"
	_ "unsafe"
)

//go:linkname getIndirectPinger example.com/linktest/hooks.otelcGet_IndirectPinger_otelState
func getIndirectPinger(*hooks.IndirectPinger) any
`)
			indHooksRS := rule.NewInstRuleSet("example.com/linktest/hooks")
			indHooksRS.PackageName = "hooks"
			indHooksRS.AddStructRule(indFile, &rule.InstStructRule{
				InstBaseRule: rule.InstBaseRule{
					Name:   "tag_indirect_pingers",
					Target: rule.NewTarget("example.com/linktest/hooks"),
				},
				Struct: rule.StructSelector{Exported: new(true), Implements: "example.com/linktest/ifacepkg.Pinger"},
				NewField: []*rule.InstStructField{
					{Name: "otelState", Type: "any", Accessors: true},
				},
			})
			pullRS := rule.NewInstRuleSet("example.com/linktest/app")
			pullRS.PackageName = "app"
			pullRS.AddFileRule(&rule.InstFileRule{
				InstBaseRule: rule.InstBaseRule{Name: "pull_indirect", Target: rule.NewTarget("**")},
				File:         "pull_indirect.go",
				Path:         "example.com/linktest/rules",
				ResolvedPath: fInd.rulesDir,
			})
			spInd := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", fInd.modDir}}
			err := spInd.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{pullRS, indHooksRS}, nil)
			require.ErrorContains(t, err, `target symbol "otelcGet_IndirectPinger_otelState" not found`)
		})

		t.Run("retains add_file method receivers when filtering by implements", func(t *testing.T) {
			t.Parallel()
			fAdd := setupLeanLinknameFixture(t)
			targetFile := filepath.Join(fAdd.modDir, "hooks", "later_closer.go")
			writeFile(t, targetFile, `package hooks

import "io"

var _ io.Closer = (*ExistingCloser)(nil)

type ExistingCloser struct{}

func (*ExistingCloser) Close() error { return nil }

type LaterCloser struct{}
`)
			writeFile(t, filepath.Join(fAdd.rulesDir, "add_close_method.go"), `//go:build ignore

package ignored

func (*LaterCloser) Close() error { return nil }
`)
			writeFile(t, filepath.Join(fAdd.rulesDir, "pull_later_closer.go"), `//go:build ignore

package ignored

import (
	"example.com/linktest/hooks"
	_ "unsafe"
)

//go:linkname getLaterCloser example.com/linktest/hooks.otelcGet_LaterCloser_otelState
func getLaterCloser(*hooks.LaterCloser) any
`)
			addHooksRS := rule.NewInstRuleSet("example.com/linktest/hooks")
			addHooksRS.PackageName = "hooks"
			addHooksRS.AddFileRule(&rule.InstFileRule{
				InstBaseRule: rule.InstBaseRule{
					Name:   "add_close_method",
					Target: rule.NewTarget("example.com/linktest/hooks"),
				},
				File:         "add_close_method.go",
				Path:         "example.com/linktest/rules",
				ResolvedPath: fAdd.rulesDir,
			})
			addHooksRS.AddStructRule(targetFile, &rule.InstStructRule{
				InstBaseRule: rule.InstBaseRule{
					Name:   "tag_later_closers",
					Target: rule.NewTarget("example.com/linktest/hooks"),
				},
				Struct: rule.StructSelector{Exported: new(true), Implements: "io.Closer"},
				NewField: []*rule.InstStructField{
					{Name: "otelState", Type: "any", Accessors: true},
				},
			})
			pullRS := rule.NewInstRuleSet("example.com/linktest/app")
			pullRS.PackageName = "app"
			pullRS.AddFileRule(&rule.InstFileRule{
				InstBaseRule: rule.InstBaseRule{Name: "pull_later_closer", Target: rule.NewTarget("**")},
				File:         "pull_later_closer.go",
				Path:         "example.com/linktest/rules",
				ResolvedPath: fAdd.rulesDir,
			})
			spAdd := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", fAdd.modDir}}
			require.NoError(
				t,
				spAdd.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{pullRS, addHooksRS}, nil),
			)

			// An unrelated struct in the same package still fails validation if add_file
			// does not add methods to that struct.
			writeFile(t, filepath.Join(fAdd.modDir, "hooks", "plain.go"), `package hooks

type Plain struct{}
`)
			writeFile(t, filepath.Join(fAdd.rulesDir, "pull_plain.go"), `//go:build ignore

package ignored

import (
	"example.com/linktest/hooks"
	_ "unsafe"
)

//go:linkname getPlain example.com/linktest/hooks.otelcGet_Plain_otelState
func getPlain(*hooks.Plain) any
`)
			addHooksRS.AddStructRule(
				filepath.Join(fAdd.modDir, "hooks", "plain.go"),
				&rule.InstStructRule{
					InstBaseRule: rule.InstBaseRule{
						Name:   "tag_later_closers",
						Target: rule.NewTarget("example.com/linktest/hooks"),
					},
					Struct: rule.StructSelector{Exported: new(true), Implements: "io.Closer"},
					NewField: []*rule.InstStructField{
						{Name: "otelState", Type: "any", Accessors: true},
					},
				},
			)
			pullPlainRS := rule.NewInstRuleSet("example.com/linktest/app")
			pullPlainRS.PackageName = "app"
			pullPlainRS.AddFileRule(&rule.InstFileRule{
				InstBaseRule: rule.InstBaseRule{Name: "pull_plain", Target: rule.NewTarget("**")},
				File:         "pull_plain.go",
				Path:         "example.com/linktest/rules",
				ResolvedPath: fAdd.rulesDir,
			})
			plainErr := spAdd.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{pullPlainRS, addHooksRS}, nil)
			require.ErrorContains(t, plainErr, `target symbol "otelcGet_Plain_otelState" not found`)
		})

		t.Run("matches local interface declared by add_file rule in target package", func(t *testing.T) {
			t.Parallel()
			fIface := setupLeanLinknameFixture(t)
			targetFile := filepath.Join(fIface.modDir, "hooks", "local_marker.go")
			writeFile(t, targetFile, `package hooks

type Marked struct{}
`)
			writeFile(t, filepath.Join(fIface.rulesDir, "add_marker_iface.go"), `//go:build ignore

package ignored

type localMarker interface {
	Mark()
}
`)
			writeFile(t, filepath.Join(fIface.rulesDir, "pull_marked.go"), `//go:build ignore

package ignored

import (
	"example.com/linktest/hooks"
	_ "unsafe"
)

//go:linkname getMarked example.com/linktest/hooks.otelcGet_Marked_otelState
func getMarked(*hooks.Marked) any
`)
			ifaceHooksRS := rule.NewInstRuleSet("example.com/linktest/hooks")
			ifaceHooksRS.PackageName = "hooks"
			ifaceHooksRS.AddFileRule(&rule.InstFileRule{
				InstBaseRule: rule.InstBaseRule{
					Name:   "add_marker_iface",
					Target: rule.NewTarget("example.com/linktest/hooks"),
				},
				File:         "add_marker_iface.go",
				Path:         "example.com/linktest/rules",
				ResolvedPath: fIface.rulesDir,
			})
			ifaceHooksRS.AddStructRule(targetFile, &rule.InstStructRule{
				InstBaseRule: rule.InstBaseRule{
					Name:   "tag_marked",
					Target: rule.NewTarget("example.com/linktest/hooks"),
				},
				Struct: rule.StructSelector{Exported: new(true), Implements: "localMarker"},
				NewField: []*rule.InstStructField{
					{Name: "otelState", Type: "any", Accessors: true},
				},
			})
			pullRS := rule.NewInstRuleSet("example.com/linktest/app")
			pullRS.PackageName = "app"
			pullRS.AddFileRule(&rule.InstFileRule{
				InstBaseRule: rule.InstBaseRule{Name: "pull_marked", Target: rule.NewTarget("**")},
				File:         "pull_marked.go",
				Path:         "example.com/linktest/rules",
				ResolvedPath: fIface.rulesDir,
			})
			spIface := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", fIface.modDir}}
			require.NoError(
				t,
				spIface.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{pullRS, ifaceHooksRS}, nil),
			)
		})

		t.Run("retains structs with embedded field whose type has an add_file method", func(t *testing.T) {
			t.Parallel()
			fEmb := setupLeanLinknameFixture(t)
			targetFile := filepath.Join(fEmb.modDir, "hooks", "embedded_closer.go")
			writeFile(t, targetFile, `package hooks

type base struct{}

type Conn struct{ base }

type PtrConn struct{ *base }

type NamedFieldPlain struct{ b base }
`)
			writeFile(t, filepath.Join(fEmb.rulesDir, "add_base_close.go"), `//go:build ignore

package ignored

func (*base) Close() error { return nil }
`)
			writeFile(t, filepath.Join(fEmb.rulesDir, "pull_embedded.go"), `//go:build ignore

package ignored

import (
	"example.com/linktest/hooks"
	_ "unsafe"
)

//go:linkname getConn example.com/linktest/hooks.otelcGet_Conn_otelState
func getConn(*hooks.Conn) any

//go:linkname getPtrConn example.com/linktest/hooks.otelcGet_PtrConn_otelState
func getPtrConn(*hooks.PtrConn) any
`)
			embHooksRS := rule.NewInstRuleSet("example.com/linktest/hooks")
			embHooksRS.PackageName = "hooks"
			embHooksRS.AddFileRule(&rule.InstFileRule{
				InstBaseRule: rule.InstBaseRule{
					Name:   "add_base_close",
					Target: rule.NewTarget("example.com/linktest/hooks"),
				},
				File:         "add_base_close.go",
				Path:         "example.com/linktest/rules",
				ResolvedPath: fEmb.rulesDir,
			})
			embHooksRS.AddStructRule(targetFile, &rule.InstStructRule{
				InstBaseRule: rule.InstBaseRule{
					Name:   "tag_embedded_closers",
					Target: rule.NewTarget("example.com/linktest/hooks"),
				},
				Struct: rule.StructSelector{Exported: new(true), Implements: "io.Closer"},
				NewField: []*rule.InstStructField{
					{Name: "otelState", Type: "any", Accessors: true},
				},
			})
			pullRS := rule.NewInstRuleSet("example.com/linktest/app")
			pullRS.PackageName = "app"
			pullRS.AddFileRule(&rule.InstFileRule{
				InstBaseRule: rule.InstBaseRule{Name: "pull_embedded", Target: rule.NewTarget("**")},
				File:         "pull_embedded.go",
				Path:         "example.com/linktest/rules",
				ResolvedPath: fEmb.rulesDir,
			})
			spEmb := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", fEmb.modDir}}
			require.NoError(
				t,
				spEmb.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{pullRS, embHooksRS}, nil),
			)

			writeFile(t, filepath.Join(fEmb.rulesDir, "pull_named_field.go"), `//go:build ignore

package ignored

import (
	"example.com/linktest/hooks"
	_ "unsafe"
)

//go:linkname getNamedFieldPlain example.com/linktest/hooks.otelcGet_NamedFieldPlain_otelState
func getNamedFieldPlain(*hooks.NamedFieldPlain) any
`)
			pullNamedRS := rule.NewInstRuleSet("example.com/linktest/app")
			pullNamedRS.PackageName = "app"
			pullNamedRS.AddFileRule(&rule.InstFileRule{
				InstBaseRule: rule.InstBaseRule{Name: "pull_named_field", Target: rule.NewTarget("**")},
				File:         "pull_named_field.go",
				Path:         "example.com/linktest/rules",
				ResolvedPath: fEmb.rulesDir,
			})
			namedErr := spEmb.validateAddFileLinknames(
				t.Context(),
				[]*rule.InstRuleSet{pullNamedRS, embHooksRS},
				nil,
			)
			require.ErrorContains(t, namedErr, `target symbol "otelcGet_NamedFieldPlain_otelState" not found`)
		})

		t.Run("retains structs when implements interface is imported only by add_file", func(t *testing.T) {
			t.Parallel()
			fExt := setupLeanLinknameFixture(t)
			writeFile(t, filepath.Join(fExt.modDir, "onlyadded", "marker.go"), `package onlyadded

type Marker interface {
	Mark()
}
`)
			targetFile := filepath.Join(fExt.modDir, "hooks", "only_added_target.go")
			writeFile(t, targetFile, `package hooks

type OnlyAddedMarked struct{}
`)
			writeFile(t, filepath.Join(fExt.rulesDir, "add_only_added_marker.go"), `//go:build ignore

package ignored

import "example.com/linktest/onlyadded"

var _ onlyadded.Marker = (*OnlyAddedMarked)(nil)

func (*OnlyAddedMarked) Mark() {}
`)
			writeFile(t, filepath.Join(fExt.rulesDir, "add_only_added_excluded.go"), `//go:build ignore && never

package ignored

import "example.com/linktest/onlyadded"

var _ onlyadded.Marker = (*OnlyAddedMarked)(nil)
`)
			writeFile(t, filepath.Join(fExt.rulesDir, "pull_only_added.go"), `//go:build ignore

package ignored

import (
	"example.com/linktest/hooks"
	_ "unsafe"
)

//go:linkname getOnlyAdded example.com/linktest/hooks.otelcGet_OnlyAddedMarked_otelState
func getOnlyAdded(*hooks.OnlyAddedMarked) any
`)
			extHooksRS := rule.NewInstRuleSet("example.com/linktest/hooks")
			extHooksRS.PackageName = "hooks"
			extHooksRS.AddFileRule(&rule.InstFileRule{
				InstBaseRule: rule.InstBaseRule{
					Name:   "add_only_added_marker",
					Target: rule.NewTarget("example.com/linktest/hooks"),
				},
				File:         "add_only_added_marker.go",
				Path:         "example.com/linktest/rules",
				ResolvedPath: fExt.rulesDir,
			})
			extHooksRS.AddStructRule(targetFile, &rule.InstStructRule{
				InstBaseRule: rule.InstBaseRule{
					Name:   "tag_only_added",
					Target: rule.NewTarget("example.com/linktest/hooks"),
				},
				Struct: rule.StructSelector{
					Exported:   new(true),
					Implements: "example.com/linktest/onlyadded.Marker",
				},
				NewField: []*rule.InstStructField{
					{Name: "otelState", Type: "any", Accessors: true},
				},
			})
			pullRS := rule.NewInstRuleSet("example.com/linktest/app")
			pullRS.PackageName = "app"
			pullRS.AddFileRule(&rule.InstFileRule{
				InstBaseRule: rule.InstBaseRule{Name: "pull_only_added", Target: rule.NewTarget("**")},
				File:         "pull_only_added.go",
				Path:         "example.com/linktest/rules",
				ResolvedPath: fExt.rulesDir,
			})
			spExt := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", fExt.modDir}}
			require.NoError(
				t,
				spExt.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{pullRS, extHooksRS}, nil),
			)

			// An add_file excluded by build constraints does not keep structs for an unseen interface.
			exclHooksRS := rule.NewInstRuleSet("example.com/linktest/hooks")
			exclHooksRS.PackageName = "hooks"
			exclHooksRS.AddFileRule(&rule.InstFileRule{
				InstBaseRule: rule.InstBaseRule{
					Name:   "add_only_added_excluded",
					Target: rule.NewTarget("example.com/linktest/hooks"),
				},
				File:         "add_only_added_excluded.go",
				Path:         "example.com/linktest/rules",
				ResolvedPath: fExt.rulesDir,
			})
			exclHooksRS.AddStructRule(targetFile, &rule.InstStructRule{
				InstBaseRule: rule.InstBaseRule{
					Name:   "tag_only_added",
					Target: rule.NewTarget("example.com/linktest/hooks"),
				},
				Struct: rule.StructSelector{
					Exported:   new(true),
					Implements: "example.com/linktest/onlyadded.Marker",
				},
				NewField: []*rule.InstStructField{
					{Name: "otelState", Type: "any", Accessors: true},
				},
			})
			exclErr := spExt.validateAddFileLinknames(
				t.Context(),
				[]*rule.InstRuleSet{pullRS, exclHooksRS},
				nil,
			)
			require.ErrorContains(t, exclErr, `target symbol "otelcGet_OnlyAddedMarked_otelState" not found`)
		})

		t.Run("matches interface reachable via exported API of direct import", func(t *testing.T) {
			t.Parallel()
			fAPI := setupLeanLinknameFixture(t)
			writeFile(t, filepath.Join(fAPI.modDir, "ifacepkg", "marker.go"), `package ifacepkg

type Marker interface {
	Mark()
}
`)
			writeFile(t, filepath.Join(fAPI.modDir, "mid", "mid.go"), `package mid

import "example.com/linktest/ifacepkg"

func Get() ifacepkg.Marker { return nil }
`)
			apiFile := filepath.Join(fAPI.modDir, "hooks", "exported_api.go")
			writeFile(t, apiFile, `package hooks

import "example.com/linktest/mid"

var _ = mid.Get

type ExportedAPIMarker struct{}

func (*ExportedAPIMarker) Mark() {}
`)
			writeFile(t, filepath.Join(fAPI.rulesDir, "pull_exported_api.go"), `//go:build ignore

package ignored

import (
	"example.com/linktest/hooks"
	_ "unsafe"
)

//go:linkname getExportedAPIMarker example.com/linktest/hooks.otelcGet_ExportedAPIMarker_otelState
func getExportedAPIMarker(*hooks.ExportedAPIMarker) any
`)
			apiHooksRS := rule.NewInstRuleSet("example.com/linktest/hooks")
			apiHooksRS.PackageName = "hooks"
			apiHooksRS.AddStructRule(apiFile, &rule.InstStructRule{
				InstBaseRule: rule.InstBaseRule{
					Name:   "tag_exported_api_markers",
					Target: rule.NewTarget("example.com/linktest/hooks"),
				},
				Struct: rule.StructSelector{
					Exported:   new(true),
					Implements: "example.com/linktest/ifacepkg.Marker",
				},
				NewField: []*rule.InstStructField{
					{Name: "otelState", Type: "any", Accessors: true},
				},
			})
			pullRS := rule.NewInstRuleSet("example.com/linktest/app")
			pullRS.PackageName = "app"
			pullRS.AddFileRule(&rule.InstFileRule{
				InstBaseRule: rule.InstBaseRule{Name: "pull_exported_api", Target: rule.NewTarget("**")},
				File:         "pull_exported_api.go",
				Path:         "example.com/linktest/rules",
				ResolvedPath: fAPI.rulesDir,
			})
			spAPI := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", fAPI.modDir}}
			require.NoError(
				t,
				spAPI.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{pullRS, apiHooksRS}, nil),
			)
		})

		t.Run("does not match unreferenced sibling interface from exported-API package", func(t *testing.T) {
			t.Parallel()
			fSib := setupLeanLinknameFixture(t)
			writeFile(t, filepath.Join(fSib.modDir, "ifacepkg", "ifaces.go"), `package ifacepkg

type Other interface {
	Other()
}

type Pinger interface {
	Ping() error
}
`)
			writeFile(t, filepath.Join(fSib.modDir, "mid", "mid.go"), `package mid

import "example.com/linktest/ifacepkg"

func Get() ifacepkg.Other { return nil }
`)
			sibFile := filepath.Join(fSib.modDir, "hooks", "sibling.go")
			writeFile(t, sibFile, `package hooks

import "example.com/linktest/mid"

var _ = mid.Get

type SiblingPinger struct{}

func (*SiblingPinger) Ping() error { return nil }
`)
			writeFile(t, filepath.Join(fSib.rulesDir, "pull_sibling.go"), `//go:build ignore

package ignored

import (
	"example.com/linktest/hooks"
	_ "unsafe"
)

//go:linkname getSiblingPinger example.com/linktest/hooks.otelcGet_SiblingPinger_otelState
func getSiblingPinger(*hooks.SiblingPinger) any
`)
			sibHooksRS := rule.NewInstRuleSet("example.com/linktest/hooks")
			sibHooksRS.PackageName = "hooks"
			sibHooksRS.AddStructRule(sibFile, &rule.InstStructRule{
				InstBaseRule: rule.InstBaseRule{
					Name:   "tag_sibling_pingers",
					Target: rule.NewTarget("example.com/linktest/hooks"),
				},
				Struct: rule.StructSelector{
					Exported:   new(true),
					Implements: "example.com/linktest/ifacepkg.Pinger",
				},
				NewField: []*rule.InstStructField{
					{Name: "otelState", Type: "any", Accessors: true},
				},
			})
			pullRS := rule.NewInstRuleSet("example.com/linktest/app")
			pullRS.PackageName = "app"
			pullRS.AddFileRule(&rule.InstFileRule{
				InstBaseRule: rule.InstBaseRule{Name: "pull_sibling", Target: rule.NewTarget("**")},
				File:         "pull_sibling.go",
				Path:         "example.com/linktest/rules",
				ResolvedPath: fSib.rulesDir,
			})
			spSib := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", fSib.modDir}}
			err := spSib.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{pullRS, sibHooksRS}, nil)
			require.ErrorContains(t, err, `target symbol "otelcGet_SiblingPinger_otelState" not found`)
		})

		t.Run("matches interface referenced by unexported method on exported named type", func(t *testing.T) {
			t.Parallel()
			fUnexp := setupLeanLinknameFixture(t)
			writeFile(t, filepath.Join(fUnexp.modDir, "ifacepkg", "pinger.go"), `package ifacepkg

type Pinger interface {
	Ping() error
}
`)
			writeFile(t, filepath.Join(fUnexp.modDir, "mid", "mid.go"), `package mid

import "example.com/linktest/ifacepkg"

type T struct{}

func (*T) use(ifacepkg.Pinger) {}
`)
			unexpFile := filepath.Join(fUnexp.modDir, "hooks", "unexp_method.go")
			writeFile(t, unexpFile, `package hooks

import "example.com/linktest/mid"

var _ mid.T

type UnexpMethodPinger struct{}

func (*UnexpMethodPinger) Ping() error { return nil }
`)
			writeFile(t, filepath.Join(fUnexp.rulesDir, "pull_unexp_method.go"), `//go:build ignore

package ignored

import (
	"example.com/linktest/hooks"
	_ "unsafe"
)

//go:linkname getUnexpMethodPinger example.com/linktest/hooks.otelcGet_UnexpMethodPinger_otelState
func getUnexpMethodPinger(*hooks.UnexpMethodPinger) any
`)
			unexpHooksRS := rule.NewInstRuleSet("example.com/linktest/hooks")
			unexpHooksRS.PackageName = "hooks"
			unexpHooksRS.AddStructRule(unexpFile, &rule.InstStructRule{
				InstBaseRule: rule.InstBaseRule{
					Name:   "tag_unexp_method_pingers",
					Target: rule.NewTarget("example.com/linktest/hooks"),
				},
				Struct: rule.StructSelector{
					Exported:   new(true),
					Implements: "example.com/linktest/ifacepkg.Pinger",
				},
				NewField: []*rule.InstStructField{
					{Name: "otelState", Type: "any", Accessors: true},
				},
			})
			pullRS := rule.NewInstRuleSet("example.com/linktest/app")
			pullRS.PackageName = "app"
			pullRS.AddFileRule(&rule.InstFileRule{
				InstBaseRule: rule.InstBaseRule{Name: "pull_unexp_method", Target: rule.NewTarget("**")},
				File:         "pull_unexp_method.go",
				Path:         "example.com/linktest/rules",
				ResolvedPath: fUnexp.rulesDir,
			})
			spUnexp := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", fUnexp.modDir}}
			require.NoError(
				t,
				spUnexp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{pullRS, unexpHooksRS}, nil),
			)
		})

		t.Run("wraps rule name when implements names non-interface type", func(t *testing.T) {
			t.Parallel()
			fBad := setupLeanLinknameFixture(t)
			badFile := filepath.Join(fBad.modDir, "hooks", "non_iface.go")
			writeFile(t, badFile, `package hooks

type AnyStruct struct{}
`)
			writeFile(t, filepath.Join(fBad.rulesDir, "pull_non_iface.go"), `//go:build ignore

package ignored

import (
	"example.com/linktest/hooks"
	_ "unsafe"
)

//go:linkname getAnyStruct example.com/linktest/hooks.otelcGet_AnyStruct_otelState
func getAnyStruct(*hooks.AnyStruct) any
`)
			badHooksRS := rule.NewInstRuleSet("example.com/linktest/hooks")
			badHooksRS.PackageName = "hooks"
			badHooksRS.AddStructRule(badFile, &rule.InstStructRule{
				InstBaseRule: rule.InstBaseRule{
					Name:   "bad_impl_rule",
					Target: rule.NewTarget("example.com/linktest/hooks"),
				},
				Struct: rule.StructSelector{Exported: new(true), Implements: "int"},
				NewField: []*rule.InstStructField{
					{Name: "otelState", Type: "any", Accessors: true},
				},
			})
			pullRS := rule.NewInstRuleSet("example.com/linktest/app")
			pullRS.PackageName = "app"
			pullRS.AddFileRule(&rule.InstFileRule{
				InstBaseRule: rule.InstBaseRule{Name: "pull_non_iface", Target: rule.NewTarget("**")},
				File:         "pull_non_iface.go",
				Path:         "example.com/linktest/rules",
				ResolvedPath: fBad.rulesDir,
			})
			spBad := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", fBad.modDir}}
			err := spBad.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{pullRS, badHooksRS}, nil)
			require.ErrorContains(t, err, `struct rule "bad_impl_rule": resolving implements "int"`)
			require.ErrorContains(t, err, `"int" is not an interface type`)
		})

		t.Run("rejects type-constraint and generic interfaces in implements", func(t *testing.T) {
			t.Parallel()
			fBad := setupLeanLinknameFixture(t)
			badFile := filepath.Join(fBad.modDir, "hooks", "constraint_iface.go")
			writeFile(t, badFile, `package hooks

type OrderedConstraint interface {
	~int | ~string
}

type GenIface[T any] interface {
	Get() T
}

type SampleStruct struct{}
`)
			writeFile(t, filepath.Join(fBad.rulesDir, "pull_constraint.go"), `//go:build ignore

package ignored

import (
	"example.com/linktest/hooks"
	_ "unsafe"
)

//go:linkname getSample example.com/linktest/hooks.otelcGet_SampleStruct_otelState
func getSample(*hooks.SampleStruct) any
`)
			pullRS := rule.NewInstRuleSet("example.com/linktest/app")
			pullRS.PackageName = "app"
			pullRS.AddFileRule(&rule.InstFileRule{
				InstBaseRule: rule.InstBaseRule{Name: "pull_constraint", Target: rule.NewTarget("**")},
				File:         "pull_constraint.go",
				Path:         "example.com/linktest/rules",
				ResolvedPath: fBad.rulesDir,
			})
			spBad := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", fBad.modDir}}

			constraintRS := rule.NewInstRuleSet("example.com/linktest/hooks")
			constraintRS.PackageName = "hooks"
			constraintRS.AddStructRule(badFile, &rule.InstStructRule{
				InstBaseRule: rule.InstBaseRule{
					Name:   "constraint_rule",
					Target: rule.NewTarget("example.com/linktest/hooks"),
				},
				Struct: rule.StructSelector{Exported: new(true), Implements: "OrderedConstraint"},
				NewField: []*rule.InstStructField{
					{Name: "otelState", Type: "any", Accessors: true},
				},
			})
			err := spBad.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{pullRS, constraintRS}, nil)
			require.ErrorContains(t, err, "type-constraint interface")

			genericRS := rule.NewInstRuleSet("example.com/linktest/hooks")
			genericRS.PackageName = "hooks"
			genericRS.AddStructRule(badFile, &rule.InstStructRule{
				InstBaseRule: rule.InstBaseRule{
					Name:   "generic_rule",
					Target: rule.NewTarget("example.com/linktest/hooks"),
				},
				Struct: rule.StructSelector{Exported: new(true), Implements: "GenIface"},
				NewField: []*rule.InstStructField{
					{Name: "otelState", Type: "any", Accessors: true},
				},
			})
			err = spBad.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{pullRS, genericRS}, nil)
			require.ErrorContains(t, err, "generic interface")
		})
	})

	t.Run("test-only pattern struct accessor rule scoped to own test binary", func(t *testing.T) {
		t.Parallel()
		f := setupLeanLinknameFixture(t)
		implFile := filepath.Join(f.modDir, "hooks", "implements_test_scoped.go")
		writeFile(t, implFile, `package hooks

import "io"

var _ io.Closer = (*TestCloser)(nil)

type TestCloser struct{}

func (*TestCloser) Close() error { return nil }
`)
		writeFile(t, filepath.Join(f.modDir, "hooks", "hooks_ext_test.go"), `package hooks_test

import "testing"

func TestHooksExt(t *testing.T) {}
`)
		writeFile(t, filepath.Join(f.modDir, "app", "app_test.go"), `package app

import "testing"

func TestApp(t *testing.T) {}
`)
		writeFile(t, filepath.Join(f.rulesDir, "pull_test_closer.go"), `//go:build ignore

package ignored

import (
	"example.com/linktest/hooks"
	_ "unsafe"
)

//go:linkname getTestCloser example.com/linktest/hooks.otelcGet_TestCloser_otelState
func getTestCloser(*hooks.TestCloser) any
`)
		hooksTestRS := rule.NewInstRuleSet("example.com/linktest/hooks")
		hooksTestRS.PackageName = "hooks"
		hooksTestRS.IsTest = true
		hooksTestRS.AddStructRule(implFile, &rule.InstStructRule{
			InstBaseRule: rule.InstBaseRule{
				Name:   "test_only_exported_closers",
				Target: rule.NewTarget("example.com/linktest/hooks"),
			},
			Struct: rule.StructSelector{Exported: new(true), Implements: "io.Closer"},
			NewField: []*rule.InstStructField{
				{Name: "otelState", Type: "any", Accessors: true},
			},
		})
		pullFR := &rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Name: "pull_test_closer", Target: rule.NewTarget("**")},
			File:         "pull_test_closer.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		}
		sp := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", f.modDir}}

		t.Run("rejects non-test consumer", func(t *testing.T) {
			appNonTestRS := rule.NewInstRuleSet("example.com/linktest/app")
			appNonTestRS.PackageName = "app"
			appNonTestRS.AddFileRule(pullFR)
			err := sp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{hooksTestRS, appNonTestRS}, nil)
			require.ErrorContains(t, err, `target symbol "otelcGet_TestCloser_otelState" not found`)
		})

		t.Run("rejects different-package test consumer", func(t *testing.T) {
			appTestRS := rule.NewInstRuleSet("example.com/linktest/app")
			appTestRS.PackageName = "app"
			appTestRS.IsTest = true
			appTestRS.AddFileRule(pullFR)
			err := sp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{hooksTestRS, appTestRS}, nil)
			require.ErrorContains(t, err, `target symbol "otelcGet_TestCloser_otelState" not found`)
		})

		t.Run("allows same-package external test consumer", func(t *testing.T) {
			hooksExtTestRS := rule.NewInstRuleSet("example.com/linktest/hooks_test")
			hooksExtTestRS.PackageName = "hooks_test"
			hooksExtTestRS.IsTest = true
			hooksExtTestRS.AddFileRule(pullFR)
			require.NoError(
				t,
				sp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{hooksTestRS, hooksExtTestRS}, nil),
			)
		})
	})

	t.Run("cross-package add_file push symbols", func(t *testing.T) {
		f := setupLinknameFixture(t)
		writeFile(t, filepath.Join(f.rulesDir, "push_in_hooks.go"), `//go:build ignore

package ignored

import _ "unsafe"

//go:linkname AddedPushFunc
func AddedPushFunc(v int) int {
	return v + 1
}

//go:linkname AddedPushVar
var AddedPushVar int

//go:linkname localTwoArgPush example.com/linktest/hooks%2ev2.TwoArgPushed
func localTwoArgPush() {}
`)
		writeFile(t, filepath.Join(f.rulesDir, "excluded_push.go"), `//go:build ignore && never_enabled_linkname_tag

package ignored

import _ "unsafe"

//go:linkname ExcludedPushFunc
func ExcludedPushFunc() {}
`)
		writeFile(t, filepath.Join(f.rulesDir, "pull_in_app.go"), `//go:build ignore

package ignored

import _ "unsafe"

//go:linkname callAdded example.com/linktest/hooks.AddedPushFunc
func callAdded(v int) int

//go:linkname addedVar example.com/linktest/hooks.AddedPushVar
var addedVar int

//go:linkname callTwoArg example.com/linktest/hooks%2ev2.TwoArgPushed
func callTwoArg()
`)
		pkgARS := rule.NewInstRuleSet("example.com/linktest/hooks")
		pkgARS.PackageName = "hooks"
		pkgARS.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Name: "push_rule", Target: rule.NewTarget("example.com/linktest/hooks")},
			File:         "push_in_hooks.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})
		pkgARS.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{
				Name:   "excluded_push_rule",
				Target: rule.NewTarget("example.com/linktest/hooks"),
			},
			File:         "excluded_push.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})

		pkgBRS := rule.NewInstRuleSet("example.com/linktest/app")
		pkgBRS.PackageName = "app"
		pkgBRS.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Name: "pull_rule", Target: rule.NewTarget("example.com/linktest/app")},
			File:         "pull_in_app.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})

		sp := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", f.modDir}}
		require.NoError(t, sp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{pkgARS, pkgBRS}, nil))

		writeFile(t, filepath.Join(f.rulesDir, "pull_excluded.go"), `//go:build ignore

package ignored

import _ "unsafe"

//go:linkname callExcluded example.com/linktest/hooks.ExcludedPushFunc
func callExcluded()
`)
		pullExcludedRS := rule.NewInstRuleSet("example.com/linktest/app")
		pullExcludedRS.PackageName = "app"
		pullExcludedRS.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{
				Name:   "pull_excluded_rule",
				Target: rule.NewTarget("example.com/linktest/app"),
			},
			File:         "pull_excluded.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})
		err := sp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{pkgARS, pullExcludedRS}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), `target symbol "ExcludedPushFunc" not found`)

		writeFile(t, filepath.Join(f.rulesDir, "pull_renamed_local.go"), `//go:build ignore

package ignored

import _ "unsafe"

//go:linkname callRenamedLocal example.com/linktest/hooks.localTwoArgPush
func callRenamedLocal()
`)
		pullRenamedRS := rule.NewInstRuleSet("example.com/linktest/app")
		pullRenamedRS.PackageName = "app"
		pullRenamedRS.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{
				Name:   "pull_renamed_local_rule",
				Target: rule.NewTarget("example.com/linktest/app"),
			},
			File:         "pull_renamed_local.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})
		err = sp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{pkgARS, pullRenamedRS}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), `target symbol "localTwoArgPush" not found`)
	})

	t.Run("genuinely missing symbol still fails alongside rule-added symbols", func(t *testing.T) {
		f := setupLinknameFixture(t)
		writeFile(t, filepath.Join(f.rulesDir, "push_other.go"), `//go:build ignore

package ignored

import _ "unsafe"

//go:linkname RealAddedFunc
func RealAddedFunc() {}
`)
		writeFile(t, filepath.Join(f.rulesDir, "missing_pull.go"), `//go:build ignore

package ignored

import _ "unsafe"

//go:linkname missingFn example.com/linktest/hooks.StillMissing
func missingFn()
`)
		hooksRS := rule.NewInstRuleSet("example.com/linktest/hooks")
		hooksRS.PackageName = "hooks"
		hooksRS.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{
				Name:   "push_other_rule",
				Target: rule.NewTarget("example.com/linktest/hooks"),
			},
			File:         "push_other.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})
		appRS := rule.NewInstRuleSet("example.com/linktest/app")
		appRS.PackageName = "app"
		appRS.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{
				Name:   "missing_pull_rule",
				Target: rule.NewTarget("example.com/linktest/app"),
			},
			File:         "missing_pull.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})

		sp := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", f.modDir}}
		err := sp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{hooksRS, appRS}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), `target symbol "StillMissing" not found`)

		writeFile(t, filepath.Join(f.rulesDir, "self_pull_missing.go"), `//go:build ignore

package ignored

import _ "unsafe"

//go:linkname SelfMissingFunc example.com/linktest/app.SelfMissingFunc
func SelfMissingFunc()
`)
		selfFuncRS := rule.NewInstRuleSet("example.com/linktest/app")
		selfFuncRS.PackageName = "app"
		selfFuncRS.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Name: "self_pull_func", Target: rule.NewTarget("example.com/linktest/app")},
			File:         "self_pull_missing.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})
		err = sp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{selfFuncRS}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), `target symbol "SelfMissingFunc" not found`)

		writeFile(t, filepath.Join(f.rulesDir, "self_pull_var_missing.go"), `//go:build ignore

package ignored

import _ "unsafe"

//go:linkname SelfMissingVar example.com/linktest/app.SelfMissingVar
var SelfMissingVar int
`)
		selfVarRS := rule.NewInstRuleSet("example.com/linktest/app")
		selfVarRS.PackageName = "app"
		selfVarRS.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Name: "self_pull_var", Target: rule.NewTarget("example.com/linktest/app")},
			File:         "self_pull_var_missing.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})
		err = sp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{selfVarRS}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), `target symbol "SelfMissingVar" not found`)
	})

	t.Run("main package rule-added symbol mapping", func(t *testing.T) {
		f := setupLinknameFixture(t)
		singleFile := filepath.Join(f.modDir, "solo_main.go")
		writeFile(t, singleFile, `package main

type soloStruct struct{}

func main() {}
`)
		writeFile(t, filepath.Join(f.rulesDir, "main_added.go"), `//go:build ignore

package ignored

import _ "unsafe"

//go:linkname AddedMainFunc
func AddedMainFunc() int {
	return 1
}
`)
		writeFile(t, filepath.Join(f.rulesDir, "pull_main_added.go"), `//go:build ignore

package ignored

import _ "unsafe"

//go:linkname callAddedMain main.AddedMainFunc
func callAddedMain() int

//go:linkname getSoloField main.otelcGet_soloStruct_traceID
func getSoloField(*soloStruct) string
`)
		mainRS := rule.NewInstRuleSet(pkgload.CommandLineArgumentsPackage)
		mainRS.PackageName = mainPackagePath
		mainRS.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Name: "main_added_rule", Target: rule.NewTarget("main")},
			File:         "main_added.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})
		mainRS.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Name: "pull_main_added_rule", Target: rule.NewTarget("main")},
			File:         "pull_main_added.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})
		mainRS.AddStructRule(singleFile, &rule.InstStructRule{
			InstBaseRule: rule.InstBaseRule{Name: "main_struct_accessor", Target: rule.NewTarget("main")},
			Struct:       rule.NewStructSelector("soloStruct"),
			NewField:     []*rule.InstStructField{{Name: "traceID", Type: "string", Accessors: true}},
		})

		sp := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", f.modDir}}
		allPkgs := []*packages.Package{{
			Name:    mainPackagePath,
			PkgPath: pkgload.CommandLineArgumentsPackage,
			GoFiles: []string{singleFile},
		}}
		require.NoError(t, sp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{mainRS}, allPkgs))
	})

	t.Run("dotless non-stdlib module accepts unmarked rule-added symbols", func(t *testing.T) {
		modDir := t.TempDir()
		rulesDir := filepath.Join(modDir, "rules")
		writeFile(t, filepath.Join(modDir, "go.mod"), "module myapp\n\ngo 1.25.0\n")
		writeFile(t, filepath.Join(modDir, "hooks", "hooks.go"), "package hooks\n\nfunc Existing() {}\n")
		writeFile(t, filepath.Join(modDir, "app", "app.go"), "package app\n\nfunc Use() {}\n")
		writeFile(t, filepath.Join(rulesDir, "add_unmarked.go"), `//go:build ignore

package ignored

func UnmarkedUserFunc() int {
	return 7
}
`)
		writeFile(t, filepath.Join(rulesDir, "pull_unmarked.go"), `//go:build ignore

package ignored

import _ "unsafe"

//go:linkname callUnmarked myapp/hooks.UnmarkedUserFunc
func callUnmarked() int
`)
		hooksRS := rule.NewInstRuleSet("myapp/hooks")
		hooksRS.PackageName = "hooks"
		hooksRS.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Name: "add_unmarked", Target: rule.NewTarget("myapp/hooks")},
			File:         "add_unmarked.go",
			Path:         "myapp/rules",
			ResolvedPath: rulesDir,
		})
		appRS := rule.NewInstRuleSet("myapp/app")
		appRS.PackageName = "app"
		appRS.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Name: "pull_unmarked", Target: rule.NewTarget("myapp/app")},
			File:         "pull_unmarked.go",
			Path:         "myapp/rules",
			ResolvedPath: rulesDir,
		})

		sp := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", modDir}}
		require.NoError(t, sp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{hooksRS, appRS}, nil))
	})

	t.Run("collectRuleAddedSymbols edge and error paths", func(t *testing.T) {
		f := setupLinknameFixture(t)
		sp := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", f.modDir}}

		_, ok := parseOneArgLinknameComment("// go:linkname Prose")
		assert.False(t, ok)
		_, ok = parseOneArgLinknameComment("//go:linkname _")
		assert.False(t, ok)
		_, ok = parseOneArgLinknameComment("//go:linkname a b")
		assert.False(t, ok)
		sym, ok := parseOneArgLinknameComment("//go:linkname\tExportedSym")
		require.True(t, ok)
		assert.Equal(t, "ExportedSym", sym)

		var emptyMap linknameRuleSymbols
		emptyMap.add("", "", "Sym", linknameAddedDecl{marked: true})
		emptyMap.add("pkg", "", "", linknameAddedDecl{marked: true})
		assert.Empty(t, emptyMap.decls)
		emptyMap.add("pkg", "", "Marked", linknameAddedDecl{marked: true})
		emptyMap.add("pkg", "", "Marked", linknameAddedDecl{marked: false})
		assert.True(t, emptyMap.allows("pkg", "", "Marked", true))
		assert.True(t, emptyMap.allows("pkg", "other", "Marked", true))
		emptyMap.add("pkg", "pkg", "TestOnly", linknameAddedDecl{marked: true})
		assert.False(t, emptyMap.allows("pkg", "", "TestOnly", false))
		assert.False(t, emptyMap.allows("pkg", "other", "TestOnly", false))
		assert.True(t, emptyMap.allows("pkg", "pkg", "TestOnly", true))
		emptyMap.add("main", "main", "TestMainSym", linknameAddedDecl{marked: false})
		assert.False(t, emptyMap.allows("main", "", "TestMainSym", false))
		assert.True(t, emptyMap.allows("main", "pkg", "TestMainSym", false))

		writeFile(t, filepath.Join(f.rulesDir, "mixed_decls.go"), `//go:build ignore

package ignored

import _ "unsafe"

const ignoredConst = 1

type ignoredType struct{}

var (
	_          = 0
	PlainVar   int
	PushedVar  = 42
)

//go:linkname PushedVar example.com/linktest/hooks%2ev2.RenamedVar

func init() {
	//go:linkname insideBodyIgnored
}

func (ignoredType) methodIgnored() {}

func bodylessIgnored()
`)
		frMixed := &rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Name: "mixed_rule", Target: rule.NewTarget("example.com/linktest/hooks")},
			File:         "mixed_decls.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		}
		hooksRS := rule.NewInstRuleSet("example.com/linktest/hooks")
		hooksRS.PackageName = "hooks"
		hooksRS.AddFileRule(nil)
		hooksRS.AddFileRule(frMixed)
		hooksRS.AddFileRule(frMixed)
		hooksRS.AddStructRule(filepath.Join(f.modDir, "hooks", "hooks.go"), nil)
		hooksRS.AddStructRule(filepath.Join(f.modDir, "hooks", "hooks.go"), &rule.InstStructRule{
			Struct:   rule.NewStructSelector("Config"),
			NewField: []*rule.InstStructField{nil},
		})

		added, err := sp.collectRuleAddedSymbols([]*rule.InstRuleSet{nil, hooksRS})
		require.NoError(t, err)
		assert.True(t, added.allows("example.com/linktest/hooks", "", "PlainVar", false))
		assert.False(t, added.allows("example.com/linktest/hooks", "", "PlainVar", true))
		assert.False(t, added.allows("example.com/linktest/hooks", "", "PushedVar", false))
		assert.True(t, added.allows("example.com/linktest/hooks.v2", "", "RenamedVar", true))
		assert.False(t, added.allows("example.com/linktest/hooks", "", "init", false))
		assert.False(t, added.allows("example.com/linktest/hooks", "", "bodylessIgnored", false))

		missingRS := rule.NewInstRuleSet("example.com/linktest/hooks")
		missingRS.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Name: "missing_file", Target: rule.NewTarget("**")},
			File:         "missing.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})
		_, err = sp.collectRuleAddedSymbols([]*rule.InstRuleSet{missingRS})
		require.Error(t, err)

		missingPatternStructRS := rule.NewInstRuleSet("example.com/linktest/hooks")
		missingPatternStructRS.AddStructRule(
			filepath.Join(f.modDir, "hooks", "does_not_exist.go"),
			&rule.InstStructRule{
				Struct:   rule.StructSelector{Exported: new(true)},
				NewField: []*rule.InstStructField{{Name: "otelState", Type: "any", Accessors: true}},
			},
		)
		_, err = sp.collectRuleAddedSymbols([]*rule.InstRuleSet{missingPatternStructRS})
		require.ErrorContains(t, err, "parsing target source file")

		writeFile(t, filepath.Join(f.rulesDir, "bad_rule_constr.go"), "//go:build (broken\n\npackage ignored\n")
		badConstrRS := rule.NewInstRuleSet("example.com/linktest/hooks")
		badConstrRS.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Name: "bad_constr", Target: rule.NewTarget("**")},
			File:         "bad_rule_constr.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})
		_, err = sp.collectRuleAddedSymbols([]*rule.InstRuleSet{badConstrRS})
		require.ErrorContains(t, err, "matching build constraints")

		writeFile(t, filepath.Join(f.rulesDir, "bad_rule_syntax.go"), "package ignored\nfunc broken(\n")
		badSyntaxRS := rule.NewInstRuleSet("example.com/linktest/hooks")
		badSyntaxRS.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Name: "bad_syntax", Target: rule.NewTarget("**")},
			File:         "bad_rule_syntax.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})
		_, err = sp.collectRuleAddedSymbols([]*rule.InstRuleSet{badSyntaxRS})
		require.ErrorContains(t, err, "parsing rule source file")

		writeFile(t, filepath.Join(f.rulesDir, "bad_other_pkg_syntax.go"), "package ignored\nfunc broken(\n")
		writeFile(t, filepath.Join(f.rulesDir, "valid_pull_only.go"), `//go:build ignore

package ignored

import _ "unsafe"

//go:linkname callBasic example.com/linktest/hooks.HookFunc
func callBasic()
`)
		validAppRS := rule.NewInstRuleSet("example.com/linktest/app")
		validAppRS.PackageName = "app"
		validAppRS.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Name: "valid_pull", Target: rule.NewTarget("example.com/linktest/app")},
			File:         "valid_pull_only.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})
		badOtherRS := rule.NewInstRuleSet("example.com/linktest/hooks")
		badOtherRS.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Name: "bad_other", Target: rule.NewTarget("example.com/linktest/hooks")},
			File:         "bad_other_pkg_syntax.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})
		err = sp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{validAppRS, badOtherRS}, nil)
		require.ErrorContains(t, err, "parsing rule source file")
	})

	t.Run("scopes rule-added symbols by test binary owner", func(t *testing.T) {
		f := setupLinknameFixture(t)
		sp := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", f.modDir}}

		writeFile(t, filepath.Join(f.rulesDir, "test_only_def.go"), `//go:build ignore

package ignored

import _ "unsafe"

func TestOnlyRuleHelper() {}

//go:linkname testOnlyPush example.com/linktest/hooks.TestOnlyPushed
func testOnlyPush() {}
`)
		writeFile(t, filepath.Join(f.rulesDir, "pull_test_only.go"), `//go:build ignore

package ignored

import _ "unsafe"

//go:linkname pullTestOnly example.com/linktest/hooks.TestOnlyRuleHelper
func pullTestOnly()
`)

		testOnlyDefFR := &rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{
				Name:   "test_only_def",
				Target: rule.NewTarget("example.com/linktest/hooks"),
			},
			File:         "test_only_def.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		}
		pullAppFR := &rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{
				Name:   "pull_test_only_app",
				Target: rule.NewTarget("example.com/linktest/app"),
			},
			File:         "pull_test_only.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		}
		pullHooksFR := &rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{
				Name:   "pull_test_only_hooks",
				Target: rule.NewTarget("example.com/linktest/hooks"),
			},
			File:         "pull_test_only.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		}

		hooksTestRS := rule.NewInstRuleSet("example.com/linktest/hooks")
		hooksTestRS.PackageName = "hooks"
		hooksTestRS.IsTest = true
		hooksTestRS.AddFileRule(testOnlyDefFR)
		hooksTestRS.AddStructRule(filepath.Join(f.modDir, "hooks", "hooks.go"), &rule.InstStructRule{
			Struct: rule.StructSelector{Name: "Config"},
			NewField: []*rule.InstStructField{
				{Name: "testTag", Type: "string", Accessors: true},
			},
		})

		hooksNonTestRS := rule.NewInstRuleSet("example.com/linktest/hooks")
		hooksNonTestRS.PackageName = "hooks"
		hooksNonTestRS.AddFileRule(testOnlyDefFR)

		appNonTestRS := rule.NewInstRuleSet("example.com/linktest/app")
		appNonTestRS.PackageName = "app"
		appNonTestRS.AddFileRule(pullAppFR)

		appTestRS := rule.NewInstRuleSet("example.com/linktest/app")
		appTestRS.PackageName = "app"
		appTestRS.IsTest = true
		appTestRS.AddFileRule(pullAppFR)

		hooksExtTestPullRS := rule.NewInstRuleSet("example.com/linktest/hooks_test")
		hooksExtTestPullRS.PackageName = "hooks_test"
		hooksExtTestPullRS.IsTest = true
		hooksExtTestPullRS.AddFileRule(pullHooksFR)

		t.Run("rejects non-test pull of test-only symbol", func(t *testing.T) {
			err := sp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{hooksTestRS, appNonTestRS}, nil)
			require.ErrorContains(t, err, `target symbol "TestOnlyRuleHelper" not found`)
		})

		t.Run("rejects different-package test pull of test-only symbol", func(t *testing.T) {
			err := sp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{hooksTestRS, appTestRS}, nil)
			require.ErrorContains(t, err, `target symbol "TestOnlyRuleHelper" not found`)
		})

		t.Run("allows same-package external test pull of test-only symbol", func(t *testing.T) {
			err := sp.validateAddFileLinknames(
				t.Context(),
				[]*rule.InstRuleSet{hooksTestRS, hooksExtTestPullRS},
				nil,
			)
			require.NoError(t, err)
		})

		t.Run("records non-test entry even when test rule set is visited first", func(t *testing.T) {
			err := sp.validateAddFileLinknames(
				t.Context(),
				[]*rule.InstRuleSet{hooksTestRS, hooksNonTestRS, appNonTestRS},
				nil,
			)
			require.NoError(t, err)
		})

		t.Run("allows test pull of non-test symbol", func(t *testing.T) {
			err := sp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{hooksNonTestRS, appTestRS}, nil)
			require.NoError(t, err)
		})

		t.Run("scopes test-only accessors, two-arg pushes, and main package tests", func(t *testing.T) {
			mainTestRS := rule.NewInstRuleSet("example.com/linktest/cmd/app")
			mainTestRS.PackageName = "main"
			mainTestRS.IsTest = true
			mainTestRS.AddFileRule(testOnlyDefFR)

			added, err := sp.collectRuleAddedSymbols([]*rule.InstRuleSet{hooksTestRS, mainTestRS})
			require.NoError(t, err)

			const hooksPkg = "example.com/linktest/hooks"
			const appPkg = "example.com/linktest/app"
			getter := rule.StructFieldGetterName("Config", "testTag")

			assert.False(t, added.allows(hooksPkg, "", getter, true))
			assert.False(t, added.allows(hooksPkg, appPkg, getter, true))
			assert.True(t, added.allows(hooksPkg, hooksPkg, getter, true))

			assert.False(t, added.allows(hooksPkg, "", "TestOnlyPushed", true))
			assert.False(t, added.allows(hooksPkg, appPkg, "TestOnlyPushed", true))
			assert.True(t, added.allows(hooksPkg, hooksPkg, "TestOnlyPushed", true))

			const mainPkg = "example.com/linktest/cmd/app"
			assert.False(t, added.allows("main", "", "TestOnlyRuleHelper", false))
			assert.False(t, added.allows("main", mainPkg, "TestOnlyRuleHelper", false))
			assert.True(t, added.allows(mainPkg, mainPkg, "TestOnlyRuleHelper", false))
		})
	})

	t.Run("production package with _test suffix allows ordinary pull", func(t *testing.T) {
		f := setupLinknameFixture(t)
		writeFile(t, filepath.Join(f.modDir, "foo_test", "foo.go"), "package foo_test\n\nfunc Existing() {}\n")
		writeFile(t, filepath.Join(f.rulesDir, "add_in_foo_test.go"), `//go:build ignore

package ignored

func ProdTestSuffixFunc() int {
	return 9
}
`)
		writeFile(t, filepath.Join(f.rulesDir, "pull_from_foo_test.go"), `//go:build ignore

package ignored

import _ "unsafe"

//go:linkname callProdTestSuffix example.com/linktest/foo_test.ProdTestSuffixFunc
func callProdTestSuffix() int
`)
		fooTestRS := rule.NewInstRuleSet("example.com/linktest/foo_test")
		fooTestRS.PackageName = "foo_test"
		fooTestRS.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{
				Name:   "add_in_foo_test",
				Target: rule.NewTarget("example.com/linktest/foo_test"),
			},
			File:         "add_in_foo_test.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})
		appRS := rule.NewInstRuleSet("example.com/linktest/app")
		appRS.PackageName = "app"
		appRS.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{
				Name:   "pull_from_foo_test",
				Target: rule.NewTarget("example.com/linktest/app"),
			},
			File:         "pull_from_foo_test.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})

		sp := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", f.modDir}}
		require.NoError(t, sp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{fooTestRS, appRS}, nil))
	})

	t.Run("file-mode main allows unmarked rule-added symbol", func(t *testing.T) {
		f := setupLinknameFixture(t)
		singleFile := filepath.Join(f.modDir, "unmarked_main.go")
		writeFile(t, singleFile, "package main\n\nfunc main() {}\n")
		writeFile(t, filepath.Join(f.rulesDir, "main_unmarked_add.go"), `//go:build ignore

package ignored

func UnmarkedMainHelper() int {
	return 42
}
`)
		writeFile(t, filepath.Join(f.rulesDir, "main_unmarked_pull.go"), `//go:build ignore

package ignored

import _ "unsafe"

//go:linkname callUnmarkedMain main.UnmarkedMainHelper
func callUnmarkedMain() int
`)
		mainRS := rule.NewInstRuleSet(pkgload.CommandLineArgumentsPackage)
		mainRS.PackageName = mainPackagePath
		mainRS.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Name: "main_unmarked_add", Target: rule.NewTarget("main")},
			File:         "main_unmarked_add.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})
		appRS := rule.NewInstRuleSet("example.com/linktest/app")
		appRS.PackageName = "app"
		appRS.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{
				Name:   "main_unmarked_pull",
				Target: rule.NewTarget("example.com/linktest/app"),
			},
			File:         "main_unmarked_pull.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})

		sp := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", f.modDir}}
		allPkgs := []*packages.Package{{
			Name:    mainPackagePath,
			PkgPath: pkgload.CommandLineArgumentsPackage,
			GoFiles: []string{singleFile},
		}}
		require.NoError(t, sp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{mainRS, appRS}, allPkgs))
	})

	t.Run("validates kind, signature, and noescape on rule-added add_file symbols", func(t *testing.T) {
		f := setupLinknameFixture(t)
		sp := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", f.modDir}}
		runtimeRS := toolruntime.BuildRuleSet("", "")

		writeFile(t, filepath.Join(f.rulesDir, "hooks_added_defs.go"), `//go:build ignore

package ignored

import (
	"context"
	_ "unsafe"
)

//go:linkname AddedWithCtx
func AddedWithCtx(ctx context.Context) context.Context {
	return ctx
}

//go:linkname AddedCounter
var AddedCounter int

//go:linkname AddedFuncLitVar
var AddedFuncLitVar = func(v int) int {
	return missingStructField.x + v
}
`)
		hooksRS := rule.NewInstRuleSet("example.com/linktest/hooks")
		hooksRS.PackageName = "hooks"
		hooksRS.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{
				Name:   "hooks_added_defs",
				Target: rule.NewTarget("example.com/linktest/hooks"),
			},
			File:         "hooks_added_defs.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})

		newAppRS := func(name, file, content string) *rule.InstRuleSet {
			writeFile(t, filepath.Join(f.rulesDir, file), content)
			rs := rule.NewInstRuleSet("example.com/linktest/app")
			rs.PackageName = "app"
			rs.AddFileRule(&rule.InstFileRule{
				InstBaseRule: rule.InstBaseRule{Name: name, Target: rule.NewTarget("example.com/linktest/app")},
				File:         file,
				Path:         "example.com/linktest/rules",
				ResolvedPath: f.rulesDir,
			})
			return rs
		}

		t.Run("valid pull of add_file symbol using imported type and func literal var", func(t *testing.T) {
			appRS := newAppRS("valid_imported_pull", "valid_imported_pull.go", `//go:build ignore

package ignored

import (
	"context"
	_ "unsafe"
)

//go:linkname callAddedWithCtx example.com/linktest/hooks.AddedWithCtx
func callAddedWithCtx(ctx context.Context) context.Context

//go:linkname addedFuncLit example.com/linktest/hooks.AddedFuncLitVar
var addedFuncLit func(int) int
`)
			require.NoError(t, sp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{hooksRS, appRS}, nil))
		})

		t.Run("rejects var pulling rule-added func", func(t *testing.T) {
			appRS := newAppRS("var_pull_func", "var_pull_func.go", `//go:build ignore

package ignored

import (
	"context"
	_ "unsafe"
)

//go:linkname wrongVar example.com/linktest/hooks.AddedWithCtx
var wrongVar func(context.Context) context.Context
`)
			err := sp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{hooksRS, appRS}, nil)
			require.ErrorContains(t, err, "declares a var, but example.com/linktest/hooks.AddedWithCtx is a func")
		})

		t.Run("rejects func pulling rule-added var", func(t *testing.T) {
			appRS := newAppRS("func_pull_var", "func_pull_var.go", `//go:build ignore

package ignored

import _ "unsafe"

//go:linkname wrongFunc example.com/linktest/hooks.AddedCounter
func wrongFunc() int
`)
			err := sp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{hooksRS, appRS}, nil)
			require.ErrorContains(t, err, "declares a func, but example.com/linktest/hooks.AddedCounter is a var")
		})

		t.Run("reports invalid types on rule-added symbols", func(t *testing.T) {
			writeFile(t, filepath.Join(f.rulesDir, "invalid_target.go"), `//go:build ignore

package ignored

func InvalidTarget(_ MissingType) {}
`)
			invalidRS := rule.NewInstRuleSet("example.com/linktest/hooks")
			invalidRS.PackageName = "hooks"
			invalidRS.AddFileRule(&rule.InstFileRule{
				InstBaseRule: rule.InstBaseRule{
					Name:   "invalid_target",
					Target: rule.NewTarget("example.com/linktest/hooks"),
				},
				File:         "invalid_target.go",
				Path:         "example.com/linktest/rules",
				ResolvedPath: f.rulesDir,
			})

			for _, tc := range []struct {
				name       string
				decl       string
				want       string
				wantDetail string
			}{
				{
					name:       "function pull reports type-check error",
					decl:       "func pullInvalidTarget(int)",
					want:       "type-checking rule-added //go:linkname target example.com/linktest/hooks.InvalidTarget",
					wantDetail: "undefined: MissingType",
				},
				{
					name: "variable pull reports kind mismatch",
					decl: "var pullInvalidTarget int",
					want: "declares a var, but example.com/linktest/hooks.InvalidTarget is a func",
				},
			} {
				t.Run(tc.name, func(t *testing.T) {
					appRS := newAppRS("pull_invalid_target", "pull_invalid_target.go", `//go:build ignore

package ignored

import _ "unsafe"

//go:linkname pullInvalidTarget example.com/linktest/hooks.InvalidTarget
`+tc.decl+"\n")
					err := sp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{invalidRS, appRS}, nil)
					require.ErrorContains(t, err, tc.want)
					if tc.wantDetail != "" {
						assert.ErrorContains(t, err, tc.wantDetail)
					}
				})
			}
		})

		t.Run("rejects signature mismatch on rule-added runtime symbol", func(t *testing.T) {
			appRS := newAppRS("sig_mismatch_runtime", "sig_mismatch_runtime.go", `//go:build ignore

package ignored

import _ "unsafe"

//go:linkname hooksSuppressed runtime.HooksSuppressed
func hooksSuppressed() int
`)
			err := sp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{runtimeRS, appRS}, nil)
			require.ErrorContains(
				t,
				err,
				"signature mismatch with runtime.HooksSuppressed: got func() int, want func() bool",
			)
		})

		t.Run("rejects noescape targeting rule-added Go function with body", func(t *testing.T) {
			appRS := newAppRS("noescape_added_func", "noescape_added_func.go", `//go:build ignore

package ignored

import _ "unsafe"

//go:noescape
//go:linkname hooksSuppressed runtime.HooksSuppressed
func hooksSuppressed() bool
`)
			err := sp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{runtimeRS, appRS}, nil)
			require.ErrorContains(t, err, "targets Go function runtime.HooksSuppressed which has a body")
		})
	})

	t.Run("validates kind, signature, and noescape on add_struct_fields accessors", func(t *testing.T) {
		f := setupLinknameFixture(t)
		sp := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", f.modDir}}

		hooksRS := rule.NewInstRuleSet("example.com/linktest/hooks")
		hooksRS.PackageName = "hooks"
		hooksRS.AddStructRule(filepath.Join(f.modDir, "hooks", "hooks.go"), &rule.InstStructRule{
			InstBaseRule: rule.InstBaseRule{
				Name:   "add_config_fields",
				Target: rule.NewTarget("example.com/linktest/hooks"),
			},
			Struct: rule.NewStructSelector("Config"),
			NewField: []*rule.InstStructField{
				{Name: "otelTrace", Type: "string", Accessors: true},
				{Name: "rawPtr", Type: "unsafe.Pointer", Accessors: true},
			},
		})

		newAppRS := func(name, file, content string) *rule.InstRuleSet {
			writeFile(t, filepath.Join(f.rulesDir, file), content)
			rs := rule.NewInstRuleSet("example.com/linktest/app")
			rs.PackageName = "app"
			rs.AddFileRule(&rule.InstFileRule{
				InstBaseRule: rule.InstBaseRule{Name: name, Target: rule.NewTarget("example.com/linktest/app")},
				File:         file,
				Path:         "example.com/linktest/rules",
				ResolvedPath: f.rulesDir,
			})
			return rs
		}

		t.Run("valid pull of struct accessors including unsafe.Pointer field", func(t *testing.T) {
			appRS := newAppRS("valid_accessor_pull", "valid_accessor_pull.go", `//go:build ignore

package ignored

import (
	"example.com/linktest/hooks"
	"unsafe"
)

//go:linkname getPtr example.com/linktest/hooks.otelcGet_Config_rawPtr
func getPtr(*hooks.Config) unsafe.Pointer

//go:linkname setPtr example.com/linktest/hooks.otelcSet_Config_rawPtr
func setPtr(*hooks.Config, unsafe.Pointer)
`)
			require.NoError(t, sp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{hooksRS, appRS}, nil))
		})

		t.Run("rejects kind mismatch on struct accessor", func(t *testing.T) {
			appRS := newAppRS("accessor_kind_mismatch", "accessor_kind_mismatch.go", `//go:build ignore

package ignored

import (
	"example.com/linktest/hooks"
	_ "unsafe"
)

//go:linkname wrongVar example.com/linktest/hooks.otelcGet_Config_otelTrace
var wrongVar func(*hooks.Config) string
`)
			err := sp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{hooksRS, appRS}, nil)
			require.ErrorContains(
				t,
				err,
				"declares a var, but example.com/linktest/hooks.otelcGet_Config_otelTrace is a func",
			)
		})

		t.Run("rejects signature mismatch on struct accessor", func(t *testing.T) {
			appRS := newAppRS("accessor_sig_mismatch", "accessor_sig_mismatch.go", `//go:build ignore

package ignored

import (
	"example.com/linktest/hooks"
	_ "unsafe"
)

//go:linkname badGet example.com/linktest/hooks.otelcGet_Config_otelTrace
func badGet(*hooks.Config) int
`)
			err := sp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{hooksRS, appRS}, nil)
			require.ErrorContains(
				t,
				err,
				"signature mismatch with example.com/linktest/hooks.otelcGet_Config_otelTrace",
			)
		})

		t.Run("rejects noescape on struct accessor", func(t *testing.T) {
			appRS := newAppRS("accessor_noescape", "accessor_noescape.go", `//go:build ignore

package ignored

import (
	"example.com/linktest/hooks"
	_ "unsafe"
)

//go:noescape
//go:linkname noescGet example.com/linktest/hooks.otelcGet_Config_otelTrace
func noescGet(*hooks.Config) string
`)
			err := sp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{hooksRS, appRS}, nil)
			require.ErrorContains(
				t,
				err,
				"targets Go function example.com/linktest/hooks.otelcGet_Config_otelTrace which has a body",
			)
		})

		t.Run("resolves package-qualified struct accessor types from struct file and rule imports", func(t *testing.T) {
			ctxFile := filepath.Join(f.modDir, "hooks", "ctx_struct.go")
			writeFile(t, ctxFile, `package hooks

import ctxpkg "context"

type CtxHolder struct {
	Base ctxpkg.Context
}
`)
			ruleImports := map[string]string{"ctxpkg": "context", "sync": "sync"}
			fset := token.NewFileSet()
			parsed, parseErr := parser.ParseFile(fset, ctxFile, nil, parser.ImportsOnly)
			require.NoError(t, parseErr)
			pkg := &packages.Package{Fset: fset, Syntax: []*goast.File{parsed}}
			imports := buildAccessorImports(pkg, linknameAddedDecl{structFile: ctxFile, structImports: ruleImports})
			assert.Equal(t, 1, strings.Count(imports, `ctxpkg "context"`))

			ctxHooksRS := rule.NewInstRuleSet("example.com/linktest/hooks")
			ctxHooksRS.PackageName = "hooks"
			ctxHooksRS.AddStructRule(ctxFile, &rule.InstStructRule{
				InstBaseRule: rule.InstBaseRule{
					Name:    "add_ctx_and_sync_fields",
					Target:  rule.NewTarget("example.com/linktest/hooks"),
					Imports: ruleImports,
				},
				Struct: rule.NewStructSelector("CtxHolder"),
				NewField: []*rule.InstStructField{
					{Name: "otelCtx", Type: "ctxpkg.Context", Accessors: true},
					{Name: "initOnce", Type: "*sync.Once", Accessors: true},
				},
			})

			validRS := newAppRS("valid_ctx_accessor", "valid_ctx_accessor.go", `//go:build ignore

package ignored

import (
	"context"
	"example.com/linktest/hooks"
	"sync"
	_ "unsafe"
)

//go:linkname getCtx example.com/linktest/hooks.otelcGet_CtxHolder_otelCtx
func getCtx(*hooks.CtxHolder) context.Context

//go:linkname getOnce example.com/linktest/hooks.otelcGet_CtxHolder_initOnce
func getOnce(*hooks.CtxHolder) *sync.Once
`)
			require.NoError(t, sp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{ctxHooksRS, validRS}, nil))

			mismatchRS := newAppRS("mismatch_ctx_accessor", "mismatch_ctx_accessor.go", `//go:build ignore

package ignored

import (
	"example.com/linktest/hooks"
	_ "unsafe"
)

//go:linkname getCtx example.com/linktest/hooks.otelcGet_CtxHolder_otelCtx
func getCtx(*hooks.CtxHolder) string
`)
			err := sp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{ctxHooksRS, mismatchRS}, nil)
			require.ErrorContains(
				t,
				err,
				"signature mismatch with example.com/linktest/hooks.otelcGet_CtxHolder_otelCtx",
			)
		})
	})

	t.Run("validates rule-added add_file symbol referencing sibling add_file type alias", func(t *testing.T) {
		f := setupLinknameFixture(t)
		sp := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", f.modDir}}

		writeFile(t, filepath.Join(f.rulesDir, "sibling_types.go"), `//go:build ignore

package ignored

type myID = string
`)
		writeFile(t, filepath.Join(f.rulesDir, "sibling_func.go"), `//go:build ignore

package ignored

import _ "unsafe"

//go:linkname GetID
func GetID() myID {
	return "id"
}
`)
		hooksRS := rule.NewInstRuleSet("example.com/linktest/hooks")
		hooksRS.PackageName = "hooks"
		hooksRS.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{
				Name:   "sibling_types",
				Target: rule.NewTarget("example.com/linktest/hooks"),
			},
			File:         "sibling_types.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})
		hooksRS.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{
				Name:   "sibling_func",
				Target: rule.NewTarget("example.com/linktest/hooks"),
			},
			File:         "sibling_func.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})

		writeFile(t, filepath.Join(f.rulesDir, "pull_sibling_ok.go"), `//go:build ignore

package ignored

import _ "unsafe"

//go:linkname getID example.com/linktest/hooks.GetID
func getID() string
`)
		okAppRS := rule.NewInstRuleSet("example.com/linktest/app")
		okAppRS.PackageName = "app"
		okAppRS.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{
				Name:   "pull_sibling_ok",
				Target: rule.NewTarget("example.com/linktest/app"),
			},
			File:         "pull_sibling_ok.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})
		require.NoError(t, sp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{hooksRS, okAppRS}, nil))

		writeFile(t, filepath.Join(f.rulesDir, "pull_sibling_bad.go"), `//go:build ignore

package ignored

import _ "unsafe"

//go:linkname getID example.com/linktest/hooks.GetID
func getID() int
`)
		badAppRS := rule.NewInstRuleSet("example.com/linktest/app")
		badAppRS.PackageName = "app"
		badAppRS.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{
				Name:   "pull_sibling_bad",
				Target: rule.NewTarget("example.com/linktest/app"),
			},
			File:         "pull_sibling_bad.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})
		err := sp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{hooksRS, badAppRS}, nil)
		require.ErrorContains(t, err, "signature mismatch with example.com/linktest/hooks.GetID")
	})

	t.Run("collectRuleAddedSymbols reuses files cached by collectLinknameBundles", func(t *testing.T) {
		f := setupLinknameFixture(t)
		pullFile := filepath.Join(f.rulesDir, "pull.go")
		siblingFile := filepath.Join(f.rulesDir, "sibling.go")
		deferredFile := filepath.Join(f.rulesDir, "deferred.go")
		excludedFile := filepath.Join(f.rulesDir, "excluded.go")

		writeFile(t, pullFile, `//go:build ignore

package ignored

import _ "unsafe"

//go:linkname getVal example.com/linktest/hooks.GetVal
func getVal() int

func EagerHelper() int { return 1 }
`)
		writeFile(t, siblingFile, `//go:build ignore

package ignored

func SiblingHelper() int { return 2 }
`)
		writeFile(t, deferredFile, `//go:build ignore

package ignored

func GetVal() int { return 3 }
`)
		writeFile(t, excludedFile, `//go:build ignore && nonexistent_tag_for_test

package ignored

import _ "unsafe"

//go:linkname ExcludedFn
func ExcludedFn() {}
`)

		appRS := rule.NewInstRuleSet("example.com/linktest/app")
		appRS.PackageName = "app"
		appRS.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Name: "pull", Target: rule.NewTarget("example.com/linktest/app")},
			File:         "pull.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})
		appRS.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Name: "sibling", Target: rule.NewTarget("example.com/linktest/app")},
			File:         "sibling.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})
		appRS.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Name: "excluded", Target: rule.NewTarget("example.com/linktest/app")},
			File:         "excluded.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})

		hooksRS := rule.NewInstRuleSet("example.com/linktest/hooks")
		hooksRS.PackageName = "hooks"
		hooksRS.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Name: "deferred", Target: rule.NewTarget("example.com/linktest/hooks")},
			File:         "deferred.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})

		sp := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", f.modDir}}
		matched := []*rule.InstRuleSet{appRS, hooksRS}
		bundles, sharedFset, cached, err := sp.collectLinknameBundlesWithCache(matched)
		require.NoError(t, err)
		require.Len(t, bundles, 1)

		for _, p := range []string{pullFile, siblingFile, deferredFile, excludedFile} {
			require.NoError(t, os.Remove(p))
		}

		added, err := sp.collectRuleAddedSymbolsWithCache(matched, sharedFset, cached)
		require.NoError(t, err)
		assert.True(t, added.allows("example.com/linktest/app", "", "EagerHelper", false))
		assert.True(t, added.allows("example.com/linktest/app", "", "SiblingHelper", false))
		assert.True(t, added.allows("example.com/linktest/hooks", "", "GetVal", false))
		assert.False(t, added.allows("example.com/linktest/app", "", "ExcludedFn", false))
		decl, ok := added.lookup("example.com/linktest/app", "", "EagerHelper", false)
		require.True(t, ok)
		assert.Same(t, sharedFset, decl.fset)
	})
}

type mapImporter map[string]*types.Package

func (m mapImporter) Import(path string) (*types.Package, error) {
	if pkg, ok := m[path]; ok {
		return pkg, nil
	}
	return nil, ex.Newf("cannot import %q", path)
}

func typeCheckSyntheticPackage(
	t *testing.T,
	path, src string,
	deps map[string]*types.Package,
) *types.Package {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path+".go", src, 0)
	require.NoError(t, err)
	conf := types.Config{Importer: mapImporter(deps)}
	pkg, err := conf.Check(path, fset, []*goast.File{file}, nil)
	require.NoError(t, err)
	return pkg
}

func TestLinknameLoadedPackageSelection(t *testing.T) {
	newPkg := func(path, name string) *packages.Package {
		return &packages.Package{PkgPath: path, Types: types.NewPackage(path, name)}
	}
	testPkg := newPkg("example.com/app_test", "app")
	basePkg := newPkg("example.com/legacy_test", "legacy")
	mainPkg := newPkg(mainPackagePath, "main")
	plainPkg := newPkg("example.com/plain", "plain")
	loaded := &linknameLoadedPackages{
		byPath: map[string]*packages.Package{
			"example.com/plain": plainPkg,
			mainPackagePath:     mainPkg,
		},
		hostPkgs: map[linknameHostKey]*packages.Package{
			{importPath: "example.com/app_test", isTest: true}: testPkg,
		},
		testBasePkgs: map[string]*packages.Package{"example.com/legacy_test": basePkg},
	}

	t.Run("nil inputs", func(t *testing.T) {
		var nilLoaded *linknameLoadedPackages
		assert.Nil(t, nilLoaded.packageForRuleSet(rule.NewInstRuleSet("example.com/plain")))
		assert.Nil(t, loaded.packageForRuleSet(nil))
	})

	t.Run("test host package wins for test rule sets", func(t *testing.T) {
		rs := rule.NewInstRuleSet("example.com/app_test")
		rs.IsTest = true
		assert.Same(t, testPkg, loaded.packageForRuleSet(rs))
	})

	t.Run("test base package is the fallback for test rule sets", func(t *testing.T) {
		rs := rule.NewInstRuleSet("example.com/legacy_test")
		rs.IsTest = true
		assert.Same(t, basePkg, loaded.packageForRuleSet(rs))
	})

	t.Run("non-test rule set uses the loaded package", func(t *testing.T) {
		assert.Same(t, plainPkg, loaded.packageForRuleSet(rule.NewInstRuleSet("example.com/plain")))
	})

	t.Run("main package rule set falls back to command-line-arguments", func(t *testing.T) {
		rs := rule.NewInstRuleSet("example.com/cmd")
		rs.PackageName = mainPackagePath
		assert.Same(t, mainPkg, loaded.packageForRuleSet(rs))
	})

	t.Run("unknown package yields nil", func(t *testing.T) {
		assert.Nil(t, loaded.packageForRuleSet(rule.NewInstRuleSet("example.com/missing")))
	})
}

func TestFilterLinknameStructsImplementingWithoutLoadedPackage(t *testing.T) {
	loaded := &linknameLoadedPackages{}
	rs := rule.NewInstRuleSet("example.com/missing")
	got, err := filterLinknameStructsImplementing(loaded, rs, nil, nil, "io.Closer")
	require.NoError(t, err)
	assert.Nil(t, got)
}

func TestFilterLinknameStructsImplementingAddFileEdges(t *testing.T) {
	parseGo := func(t *testing.T, src string) *goast.File {
		t.Helper()
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, "rule.go", src, 0)
		require.NoError(t, err)
		return file
	}

	t.Run("filesForRuleSet handles nil and empty inputs", func(t *testing.T) {
		var nilSyms *linknameRuleSymbols
		rs := rule.NewInstRuleSet("example.com/p")
		assert.Nil(t, nilSyms.filesForRuleSet(rs))

		syms := &linknameRuleSymbols{}
		assert.Nil(t, syms.filesForRuleSet(nil))
		assert.Nil(t, syms.filesForRuleSet(&rule.InstRuleSet{}))
	})

	t.Run("addedFileMethodReceivers and receiverIdentName shapes", func(t *testing.T) {
		methodFile := parseGo(t, `package ignored

type declOnly struct{}

func TopLevelFunc() {}
func (ValRecv) M1() {}
func (*PtrRecv) M2() {}
func ((*ParenRecv)) M3() {}
func (OneArg[T]) M4() {}
func (TwoArgs[A, B]) M5() {}
`)
		receivers := addedFileMethodReceivers([]*goast.File{
			methodFile,
			{
				Decls: []goast.Decl{
					&goast.FuncDecl{
						Recv: &goast.FieldList{
							List: []*goast.Field{{Type: &goast.StructType{}}},
						},
					},
				},
			},
		})
		assert.Equal(t, map[string]bool{
			"ValRecv":   true,
			"PtrRecv":   true,
			"ParenRecv": true,
			"OneArg":    true,
			"TwoArgs":   true,
		}, receivers)
	})

	t.Run("filter branches when add_file has no methods or excluded files", func(t *testing.T) {
		targetPath := filepath.Join(t.TempDir(), "target.go")
		writeFile(t, targetPath, `package p

type Match struct{}

func (Match) Error() string { return "ok" }

type LaterMatch struct{}

type Plain struct{}
`)
		parsedTarget, err := ast.ParseFileFast(targetPath)
		require.NoError(t, err)
		decls := nonGenericStructDecls(ast.FindStructTypeSpecs(parsedTarget, new(true)))
		tpkg := typeCheckSyntheticPackage(t, "example.com/p", `package p

type Match struct{}

func (Match) Error() string { return "ok" }

type LaterMatch struct{}

type Plain struct{}
`, nil)
		hostPkg := &packages.Package{PkgPath: "example.com/p", Types: tpkg}
		loaded := &linknameLoadedPackages{
			byPath: map[string]*packages.Package{"example.com/p": hostPkg},
		}

		// Interface missing and no add_file rules -> nil.
		rs := rule.NewInstRuleSet("example.com/p")
		rsNoFiles := rule.NewInstRuleSet("example.com/p")
		got, err := filterLinknameStructsImplementing(loaded, rsNoFiles, decls, nil, "example.com/p.Missing")
		require.NoError(t, err)
		assert.Nil(t, got)

		// Interface missing and add_file rule excluded by build constraints (addedFiles empty) -> nil.
		rs.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Name: "add_helper", Target: rule.NewTarget("example.com/p")},
			File:         "helper.go",
		})
		got, err = filterLinknameStructsImplementing(
			loaded,
			rs,
			decls,
			&linknameRuleSymbols{},
			"example.com/p.Missing",
		)
		require.NoError(t, err)
		assert.Nil(t, got)

		// Interface missing (e.g. declared in add_file or imported only by it) with active add_file -> decls.
		added := &linknameRuleSymbols{}
		added.addFile(rs, parseGo(t, `package ignored

func JustAFunction() {}
`))
		got, err = filterLinknameStructsImplementing(loaded, rs, decls, added, "example.com/onlyadded.Marker")
		require.NoError(t, err)
		assert.Equal(t, decls, got)

		// Interface exists (error), add_file is active but defines only free functions.
		got, err = filterLinknameStructsImplementing(loaded, rs, decls, added, "error")
		require.NoError(t, err)
		require.Len(t, got, 1)
		assert.Equal(t, "Match", got[0].Spec.Name.Name)

		// Rule set declares an add_file rule whose build constraints exclude it (addedFiles empty).
		got, err = filterLinknameStructsImplementing(loaded, rs, decls, &linknameRuleSymbols{}, "error")
		require.NoError(t, err)
		require.Len(t, got, 1)
		assert.Equal(t, "Match", got[0].Spec.Name.Name)

		// add_file adds a method on LaterMatch, keeping both Match and LaterMatch but not Plain.
		methodAdded := &linknameRuleSymbols{}
		methodAdded.addFile(rs, parseGo(t, `package ignored

func (*LaterMatch) Error() string { return "added" }
`))
		got, err = filterLinknameStructsImplementing(loaded, rs, decls, methodAdded, "error")
		require.NoError(t, err)
		require.Len(t, got, 2)
		assert.Equal(t, "Match", got[0].Spec.Name.Name)
		assert.Equal(t, "LaterMatch", got[1].Spec.Name.Name)
	})

	t.Run("walks embedded fields and type edges for add_file receivers", func(t *testing.T) {
		const src = `package p

type leaf struct{}

type aliasLeaf = leaf

type mid struct{ aliasLeaf }

type Conn struct{ *mid }

type NamedOnly struct{ l leaf }

type Cycle struct{ *Cycle }

type WithAny struct{ any }

type myInt int

type WithMyInt struct{ myInt }

type Plain struct{}
`
		targetPath := filepath.Join(t.TempDir(), "target.go")
		writeFile(t, targetPath, src)
		parsedTarget, err := ast.ParseFileFast(targetPath)
		require.NoError(t, err)
		decls := nonGenericStructDecls(ast.FindStructTypeSpecs(parsedTarget, new(true)))

		extraPath := filepath.Join(t.TempDir(), "extra.go")
		writeFile(t, extraPath, "package p\n\ntype NotInTypes struct{}\n")
		parsedExtra, err := ast.ParseFileFast(extraPath)
		require.NoError(t, err)
		decls = append(decls, nonGenericStructDecls(ast.FindStructTypeSpecs(parsedExtra, new(true)))...)

		tpkg := typeCheckSyntheticPackage(t, "example.com/p", src, nil)
		loaded := &linknameLoadedPackages{
			byPath: map[string]*packages.Package{
				"example.com/p": {PkgPath: "example.com/p", Types: tpkg},
			},
		}
		rs := rule.NewInstRuleSet("example.com/p")
		rs.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Name: "add_leaf", Target: rule.NewTarget("example.com/p")},
			File:         "leaf.go",
		})
		added := &linknameRuleSymbols{}
		added.addFile(rs, parseGo(t, `package ignored

func (*leaf) Error() string { return "leaf" }
`))

		got, err := filterLinknameStructsImplementing(loaded, rs, decls, added, "error")
		require.NoError(t, err)
		require.Len(t, got, 1)
		assert.Equal(t, "Conn", got[0].Spec.Name.Name)
	})
}

func TestLookupLinknameInterfaceErrors(t *testing.T) {
	pkg := &packages.Package{PkgPath: "example.com/p", Types: types.NewPackage("example.com/p", "p")}

	t.Run("malformed name", func(t *testing.T) {
		_, _, err := lookupLinknameInterface(pkg, nil, "io.Closer[T]")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid type name")
	})

	t.Run("missing object", func(t *testing.T) {
		iface, found, err := lookupLinknameInterface(pkg, nil, "example.com/p.Missing")
		require.NoError(t, err)
		assert.False(t, found)
		assert.Nil(t, iface)
	})

	t.Run("object is not a type", func(t *testing.T) {
		vpkg := types.NewPackage("example.com/v", "v")
		vpkg.Scope().Insert(types.NewVar(token.NoPos, vpkg, "V", types.Typ[types.Int]))
		host := &packages.Package{PkgPath: "example.com/v", Types: vpkg}
		_, _, err := lookupLinknameInterface(host, nil, "example.com/v.V")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "is not a type")
	})

	t.Run("universe lookup for unqualified names", func(t *testing.T) {
		// error is a predeclared interface, so the universe lookup finds it.
		iface, found, err := lookupLinknameInterface(pkg, nil, "error")
		require.NoError(t, err)
		assert.True(t, found)
		assert.NotNil(t, iface)
	})
}

func TestLookupLoadedObjectEdgeCases(t *testing.T) {
	pkg := types.NewPackage("example.com/p", "p")
	obj := types.NewTypeName(token.NoPos, pkg, "T", nil)
	types.NewNamed(obj, types.NewStruct(nil, nil), nil)
	pkg.Scope().Insert(obj)
	host := &packages.Package{PkgPath: "example.com/p", Types: pkg}

	assert.Nil(t, lookupLoadedObject(nil, nil, "", "T"))
	assert.Nil(t, lookupLoadedObject(&packages.Package{PkgPath: "example.com/p"}, nil, "", "T"))
	assert.Equal(t, obj, lookupLoadedObject(host, nil, "", "T"))
	assert.Equal(t, obj, lookupLoadedObject(host, nil, "example.com/p", "T"))
}

func TestCollectDirectImportPackagesUsesLoadedFallback(t *testing.T) {
	root := types.NewPackage("example.com/root", "root")
	imported := types.NewPackage("example.com/imported", "imported")
	root.SetImports([]*types.Package{imported})

	lazyTypes := types.NewPackage("example.com/lazy", "lazy")
	// The syntax-only entry carries no type information, so the helper must
	// take the types from byPath instead.
	host := &packages.Package{
		PkgPath: "example.com/root",
		Types:   root,
		Imports: map[string]*packages.Package{
			"example.com/imported": nil,
			"example.com/lazy":     {PkgPath: "example.com/lazy"},
		},
	}

	got := collectDirectImportPackages(host, map[string]*packages.Package{
		"example.com/lazy": {PkgPath: "example.com/lazy", Types: lazyTypes},
	})
	assert.Contains(t, got, imported)
	assert.Contains(t, got, lazyTypes)
	assert.NotContains(t, got, nil)
}

func TestExportedTypeFinderWalksEveryTypeShape(t *testing.T) {
	target := typeCheckSyntheticPackage(t, "example.com/target", `package target

type Marker struct{}
`, nil)

	for _, tc := range []struct {
		name   string
		midSrc string
	}{
		{
			name: "named",
			midSrc: `package mid

import "example.com/target"

var V target.Marker
`,
		},
		{
			name: "alias",
			midSrc: `package mid

import "example.com/target"

type A = target.Marker
`,
		},
		{
			name: "array",
			midSrc: `package mid

import "example.com/target"

var V [2]target.Marker
`,
		},
		{
			name: "chan",
			midSrc: `package mid

import "example.com/target"

var V chan target.Marker
`,
		},
		{
			name: "map",
			midSrc: `package mid

import "example.com/target"

var V map[string]target.Marker
`,
		},
		{
			name: "struct field",
			midSrc: `package mid

import "example.com/target"

type S struct{ F target.Marker }
`,
		},
		{
			name: "interface method",
			midSrc: `package mid

import "example.com/target"

type I interface{ M(target.Marker) }
`,
		},
		{
			name: "signature results",
			midSrc: `package mid

import "example.com/target"

func F() (int, target.Marker) { return 0, target.Marker{} }
`,
		},
		{
			name: "type parameter constraint",
			midSrc: `package mid

import "example.com/target"

type Box[T interface{ M(target.Marker) }] struct{}
`,
		},
		{
			name: "instantiated type arguments",
			midSrc: `package mid

import "example.com/target"

type Box[T any] struct{ V T }

var V Box[target.Marker]
`,
		},
		{
			name: "union term",
			midSrc: `package mid

import "example.com/target"

type U interface{ ~int | target.Marker }
`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mid := typeCheckSyntheticPackage(t, "example.com/mid", tc.midSrc,
				map[string]*types.Package{"example.com/target": target})
			host := typeCheckSyntheticPackage(t, "example.com/host", "package host\n\nimport _ \"example.com/mid\"\n",
				map[string]*types.Package{"example.com/mid": mid})
			hostPkg := &packages.Package{PkgPath: "example.com/host", Types: host}

			found := lookupLoadedObject(
				hostPkg,
				map[string]*packages.Package{"example.com/host": hostPkg},
				"example.com/target",
				"Marker",
			)
			require.NotNil(t, found, "finder did not reach the target type")
			assert.Equal(t, "Marker", found.Name())
			require.NotNil(t, found.Pkg())
			assert.Equal(t, "example.com/target", found.Pkg().Path())
		})
	}
}

func TestRefineStructAccessorSymbolsReportsParseErrors(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.go")
	rs := rule.NewInstRuleSet("example.com/p")
	rs.AddStructRule(missing, &rule.InstStructRule{
		InstBaseRule: rule.InstBaseRule{Name: "tag_closers", Target: rule.NewTarget("example.com/p")},
		Struct:       rule.StructSelector{Implements: "io.Closer"},
		NewField:     []*rule.InstStructField{{Name: "otelState", Type: "any", Accessors: true}},
	})

	err := refineStructAccessorSymbols(
		[]*rule.InstRuleSet{nil, rs},
		&linknameRuleSymbols{},
		&linknameLoadedPackages{},
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "missing.go")
}

func TestExportedTypeFinderDirectCases(t *testing.T) {
	target := types.NewPackage("example.com/target", "target")
	markerObj := types.NewTypeName(token.NoPos, target, "Marker", nil)
	types.NewNamed(markerObj, types.NewStruct(nil, nil), nil)
	newFinder := func() *exportedTypeFinder {
		return &exportedTypeFinder{
			pkgPath:  "example.com/target",
			typeName: "Marker",
			visited:  make(map[types.Type]bool),
		}
	}

	t.Run("tuple entry", func(t *testing.T) {
		tuple := types.NewTuple(
			types.NewVar(token.NoPos, nil, "A", types.Typ[types.Int]),
			types.NewVar(token.NoPos, nil, "B", markerObj.Type()),
		)
		assert.Equal(t, markerObj, newFinder().inType(tuple))
	})

	t.Run("map without a match", func(t *testing.T) {
		m := types.NewMap(types.Typ[types.Int], types.Typ[types.String])
		assert.Nil(t, newFinder().inType(m))
	})

	t.Run("nil type parameter and type argument lists", func(t *testing.T) {
		f := newFinder()
		assert.Nil(t, f.inTypeParams(nil))
		assert.Nil(t, f.inTypeList(nil))
	})

	t.Run("alias declared in the target package matches by object", func(t *testing.T) {
		aliasName := types.NewTypeName(token.NoPos, target, "Marker", nil)
		alias := types.NewAlias(aliasName, types.Typ[types.Int])
		assert.Equal(t, aliasName, newFinder().inAlias(alias))
	})
}
