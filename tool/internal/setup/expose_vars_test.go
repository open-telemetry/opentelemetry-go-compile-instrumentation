// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package setup

import (
	"bytes"
	"go/token"
	"go/types"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/packages"

	"go.opentelemetry.io/otelc/tool/internal/rule"
)

func setupExposeVarsFixture(t *testing.T) string {
	t.Helper()

	modDir := t.TempDir()
	writeFile(t, filepath.Join(modDir, "go.mod"), "module example.com/exptest\n\ngo 1.25.0\n")

	writeFile(t, filepath.Join(modDir, "lib", "internal", "priv", "priv.go"), `package priv

type Hidden struct {
	V int
}
`)

	writeFile(t, filepath.Join(modDir, "other", "other.go"), `package other

import "sync/atomic"

type foreignAliasInt = int

func MakePtr() atomic.Pointer[foreignAliasInt] {
	return atomic.Pointer[foreignAliasInt]{}
}

func MakeStruct() struct{ X foreignAliasInt } {
	return struct{ X foreignAliasInt }{X: 7}
}

func MakeIface() interface{ Get() foreignAliasInt } {
	return nil
}
`)

	writeFile(t, filepath.Join(modDir, "lib", "lib.go"), `package lib

import (
	"sync"
	"sync/atomic"
	"unsafe"

	"example.com/exptest/lib/internal/priv"
	"example.com/exptest/other"
)

type Client struct {
	Endpoint string
}

type secret struct {
	token string
}

type myIntAlias = int
type PublicSecret = secret

const maxRetries = 3

func helperFn() {}

var (
	defaultClient    = &Client{Endpoint: "https://example.com"}
	mu               sync.Mutex
	counter          int
	ptr              unsafe.Pointer
	aliasedInt       myIntAlias = 9
	localAliasAtomic atomic.Pointer[myIntAlias]
	foreignAtomic    = other.MakePtr()
	foreignStruct    = other.MakeStruct()
	foreignIface     = other.MakeIface()
	exportedAlias    PublicSecret
	hiddenVal        secret
	hiddenPtr        *secret
	hiddenAtomic     atomic.Pointer[secret]
	internalVal      priv.Hidden
	anonBadStruct    struct{ A int; b string }
	anonBadIface     interface{ close() }
	anonGoodStruct   struct{ A int }
	existingColl     int
	sliceAliased     []myIntAlias
	arrayAliased     [4]myIntAlias
	chanAliased      chan myIntAlias
	mapAliased       map[myIntAlias]*Client
	sliceHidden      []secret
	arrayHidden      [2]secret
	chanHidden       chan secret
	mapHiddenKey     map[secret]int
	mapHiddenVal     map[string]secret
)

func otelcVar_existingColl() {}

func Use() {}
`)

	writeFile(t, filepath.Join(modDir, "internal", "svc", "svc.go"), `package svc

type State struct {
	Ready bool
}

var defaultState State
`)

	writeFile(t, filepath.Join(modDir, "cmd", "a", "main.go"), `package main

type MainType struct{}

var (
	mainCount int
	mainLocal MainType
)

func main() {}
`)

	writeFile(t, filepath.Join(modDir, "cmd", "b", "main.go"), `package main

var mainCount string

func main() {}
`)

	return modDir
}

func TestValidateExposeVars(t *testing.T) {
	t.Parallel()
	modDir := setupExposeVarsFixture(t)

	tests := []struct {
		name      string
		pkgPath   string
		varNames  []string
		allPkgs   []*packages.Package
		wantErr   string
		checkVars func(*testing.T, []rule.ResolvedVar)
	}{
		{
			name:    "valid inferred pointer mutex basic unsafe and aliases",
			pkgPath: "example.com/exptest/lib",
			varNames: []string{
				"defaultClient", "mu", "counter", "ptr",
				"aliasedInt", "exportedAlias", "anonGoodStruct",
				"localAliasAtomic", "foreignAtomic", "foreignStruct", "foreignIface",
				"sliceAliased", "arrayAliased", "chanAliased", "mapAliased",
			},
			checkVars: func(t *testing.T, resolved []rule.ResolvedVar) {
				require.Len(t, resolved, 15)

				assert.Equal(t, "defaultClient", resolved[0].Name)
				assert.Equal(t, "*Client", resolved[0].Type)
				assert.Empty(t, resolved[0].Imports)

				assert.Equal(t, "mu", resolved[1].Name)
				assert.Equal(t, "otelcVarImp0.Mutex", resolved[1].Type)
				assert.Equal(t, map[string]string{"otelcVarImp0": "sync"}, resolved[1].Imports)

				assert.Equal(t, "counter", resolved[2].Name)
				assert.Equal(t, "int", resolved[2].Type)

				assert.Equal(t, "ptr", resolved[3].Name)
				assert.Equal(t, "otelcVarImp1.Pointer", resolved[3].Type)
				assert.Equal(t, map[string]string{"otelcVarImp1": "unsafe"}, resolved[3].Imports)

				assert.Equal(t, "aliasedInt", resolved[4].Name)
				assert.Equal(t, "int", resolved[4].Type)

				assert.Equal(t, "exportedAlias", resolved[5].Name)
				assert.Equal(t, "PublicSecret", resolved[5].Type)

				assert.Equal(t, "anonGoodStruct", resolved[6].Name)
				assert.Equal(t, "struct{A int}", resolved[6].Type)

				assert.Equal(t, "localAliasAtomic", resolved[7].Name)
				assert.Equal(t, "otelcVarImp2.Pointer[int]", resolved[7].Type)
				assert.Equal(t, map[string]string{"otelcVarImp2": "sync/atomic"}, resolved[7].Imports)

				assert.Equal(t, "foreignAtomic", resolved[8].Name)
				assert.Equal(t, "otelcVarImp2.Pointer[int]", resolved[8].Type)
				assert.Equal(t, map[string]string{"otelcVarImp2": "sync/atomic"}, resolved[8].Imports)

				assert.Equal(t, "foreignStruct", resolved[9].Name)
				assert.Equal(t, "struct{X int}", resolved[9].Type)
				assert.Empty(t, resolved[9].Imports)

				assert.Equal(t, "foreignIface", resolved[10].Name)
				assert.Equal(t, "interface{Get() int}", resolved[10].Type)
				assert.Empty(t, resolved[10].Imports)

				assert.Equal(t, "sliceAliased", resolved[11].Name)
				assert.Equal(t, "[]int", resolved[11].Type)

				assert.Equal(t, "arrayAliased", resolved[12].Name)
				assert.Equal(t, "[4]int", resolved[12].Type)

				assert.Equal(t, "chanAliased", resolved[13].Name)
				assert.Equal(t, "chan int", resolved[13].Type)

				assert.Equal(t, "mapAliased", resolved[14].Name)
				assert.Equal(t, "map[int]*Client", resolved[14].Type)
			},
		},
		{
			name:     "internal target exposing its own exported type without hook fails",
			pkgPath:  "example.com/exptest/internal/svc",
			varNames: []string{"defaultState"},
			wantErr:  `internal package`,
		},
		{
			name:     "slice of unexported type fails",
			pkgPath:  "example.com/exptest/lib",
			varNames: []string{"sliceHidden"},
			wantErr:  `is unexported`,
		},
		{
			name:     "array of unexported type fails",
			pkgPath:  "example.com/exptest/lib",
			varNames: []string{"arrayHidden"},
			wantErr:  `is unexported`,
		},
		{
			name:     "chan of unexported type fails",
			pkgPath:  "example.com/exptest/lib",
			varNames: []string{"chanHidden"},
			wantErr:  `is unexported`,
		},
		{
			name:     "map with unexported key fails",
			pkgPath:  "example.com/exptest/lib",
			varNames: []string{"mapHiddenKey"},
			wantErr:  `is unexported`,
		},
		{
			name:     "map with unexported value fails",
			pkgPath:  "example.com/exptest/lib",
			varNames: []string{"mapHiddenVal"},
			wantErr:  `is unexported`,
		},
		{
			name:     "missing variable fails",
			pkgPath:  "example.com/exptest/lib",
			varNames: []string{"doesNotExist"},
			wantErr:  `variable "doesNotExist" not found`,
		},
		{
			name:     "const is rejected",
			pkgPath:  "example.com/exptest/lib",
			varNames: []string{"maxRetries"},
			wantErr:  `is a const, not a package-level var`,
		},
		{
			name:     "func is rejected",
			pkgPath:  "example.com/exptest/lib",
			varNames: []string{"helperFn"},
			wantErr:  `is a func, not a package-level var`,
		},
		{
			name:     "type is rejected",
			pkgPath:  "example.com/exptest/lib",
			varNames: []string{"Client"},
			wantErr:  `is a type, not a package-level var`,
		},
		{
			name:     "unexported named type fails",
			pkgPath:  "example.com/exptest/lib",
			varNames: []string{"hiddenVal"},
			wantErr:  `is unexported`,
		},
		{
			name:     "pointer to unexported named type fails",
			pkgPath:  "example.com/exptest/lib",
			varNames: []string{"hiddenPtr"},
			wantErr:  `is unexported`,
		},
		{
			name:     "generic type argument with unexported type fails",
			pkgPath:  "example.com/exptest/lib",
			varNames: []string{"hiddenAtomic"},
			wantErr:  `is unexported`,
		},
		{
			name:     "inaccessible internal package type fails",
			pkgPath:  "example.com/exptest/lib",
			varNames: []string{"internalVal"},
			wantErr:  `internal package`,
		},
		{
			name:     "anonymous struct with unexported field fails",
			pkgPath:  "example.com/exptest/lib",
			varNames: []string{"anonBadStruct"},
			wantErr:  `unexported field`,
		},
		{
			name:     "anonymous interface with unexported method fails",
			pkgPath:  "example.com/exptest/lib",
			varNames: []string{"anonBadIface"},
			wantErr:  `unexported method`,
		},
		{
			name:     "collision with existing declaration fails",
			pkgPath:  "example.com/exptest/lib",
			varNames: []string{"existingColl"},
			wantErr:  `collides with an existing declaration`,
		},
		{
			name:     "main package basic var allowed",
			pkgPath:  "main",
			varNames: []string{"mainCount"},
			allPkgs: []*packages.Package{{
				Name:    "main",
				PkgPath: "example.com/exptest/cmd/a",
				GoFiles: []string{filepath.Join(modDir, "cmd", "a", "main.go")},
			}},
			checkVars: func(t *testing.T, resolved []rule.ResolvedVar) {
				require.Len(t, resolved, 1)
				assert.Equal(t, "int", resolved[0].Type)
			},
		},
		{
			name:     "main package named type rejected",
			pkgPath:  "main",
			varNames: []string{"mainLocal"},
			allPkgs: []*packages.Package{{
				Name:    "main",
				PkgPath: "example.com/exptest/cmd/a",
				GoFiles: []string{filepath.Join(modDir, "cmd", "a", "main.go")},
			}},
			wantErr: `declared in package main`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rs := rule.NewInstRuleSet(tt.pkgPath)
			vr := &rule.InstVarRule{
				InstBaseRule: rule.InstBaseRule{Name: "expose_test", Target: rule.NewTarget(tt.pkgPath)},
				Names:        tt.varNames,
			}
			rs.AddVarRule(vr)

			sp := &setupPhase{
				logger:     slog.New(slog.DiscardHandler),
				buildFlags: []string{"-C", modDir},
			}
			err := sp.resolveAndValidateLinknames(t.Context(), []*rule.InstRuleSet{rs}, tt.allPkgs)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			if tt.checkVars != nil {
				tt.checkVars(t, vr.ResolvedVars)
			}
		})
	}
}

func TestValidateExposeVars_MultipleMainPackages(t *testing.T) {
	t.Parallel()
	modDir := setupExposeVarsFixture(t)
	mainA := filepath.Join(modDir, "cmd", "a", "main.go")
	mainB := filepath.Join(modDir, "cmd", "b", "main.go")

	rsA := rule.NewInstRuleSet("main")
	vrA := &rule.InstVarRule{
		InstBaseRule: rule.InstBaseRule{Name: "expose_main", Target: rule.NewTarget("main")},
		Names:        []string{"mainCount"},
		TargetFile:   mainA,
	}
	rsA.AddVarRule(vrA)

	rsB := rule.NewInstRuleSet("main")
	vrB := &rule.InstVarRule{
		InstBaseRule: rule.InstBaseRule{Name: "expose_main", Target: rule.NewTarget("main")},
		Names:        []string{"mainCount"},
		TargetFile:   mainB,
	}
	rsB.AddVarRule(vrB)

	allPkgs := []*packages.Package{
		{Name: "main", PkgPath: "example.com/exptest/cmd/a", GoFiles: []string{mainA}},
		{Name: "main", PkgPath: "example.com/exptest/cmd/b", GoFiles: []string{mainB}},
	}

	sp := &setupPhase{
		logger:     slog.New(slog.DiscardHandler),
		buildFlags: []string{"-C", modDir},
	}
	require.NoError(t, sp.resolveAndValidateLinknames(t.Context(), []*rule.InstRuleSet{rsA, rsB}, allPkgs))

	require.Len(t, vrA.ResolvedVars, 1)
	assert.Equal(t, "int", vrA.ResolvedVars[0].Type)

	require.Len(t, vrB.ResolvedVars, 1)
	assert.Equal(t, "string", vrB.ResolvedVars[0].Type)
}

func TestValidateExposeVars_SkipsHookPackagesWithoutMarker(t *testing.T) {
	t.Parallel()
	modDir := setupExposeVarsFixture(t)
	unrelatedDir := filepath.Join(modDir, "unrelatedhooks")
	writeFile(t, filepath.Join(unrelatedDir, "hooks.go"), `package unrelatedhooks

func BeforeUse() {
	_ = thisDoesNotCompileBecausePackageIsNotLoaded
}
`)

	libRS := rule.NewInstRuleSet("example.com/exptest/lib")
	libRS.PackageName = "lib"
	libRS.AddVarRule(&rule.InstVarRule{
		InstBaseRule: rule.InstBaseRule{Name: "expose_lib", Target: rule.NewTarget("example.com/exptest/lib")},
		Names:        []string{"mu"},
	})
	libRS.AddFuncRule(filepath.Join(modDir, "lib", "lib.go"), &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{Name: "hook_use", Target: rule.NewTarget("example.com/exptest/lib")},
		Func:         "Use",
		Before:       "BeforeUse",
		Path:         "example.com/exptest/unrelatedhooks",
		ResolvedPath: unrelatedDir,
	})

	hookPaths := collectHookPackagesForExposeVars([]*rule.InstRuleSet{libRS}, nil)
	assert.Empty(t, hookPaths)

	sp := &setupPhase{
		logger:     slog.New(slog.DiscardHandler),
		buildFlags: []string{"-C", modDir},
	}
	require.NoError(t, sp.resolveAndValidateLinknames(t.Context(), []*rule.InstRuleSet{libRS}, nil))
}

func TestValidateExposeVars_LinknamePullValidation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		hookSrc   string
		bridgeSrc string
		wantErr   string
		wantOwner string
		wantWarn  string
	}{
		{
			name: "matching hook and add_file linknames pass",
			hookSrc: `package hooks

import (
	"sync"
	_ "unsafe"

	"example.com/exptest/lib"
)

//go:linkname getClient example.com/exptest/lib.otelcVar_defaultClient
func getClient() **lib.Client

//go:linkname getMu example.com/exptest/lib.otelcVar_mu
func getMu() *sync.Mutex

func BeforeUse() {
	_ = getClient()
	_ = getMu()
}
`,
			bridgeSrc: `//go:build ignore

package ignored

import (
	"sync"
	_ "unsafe"
)

//go:linkname bridgeMu example.com/exptest/lib.otelcVar_mu
func bridgeMu() *sync.Mutex
`,
		},
		{
			name: "hook signature mismatch fails in setup with hook package owner",
			hookSrc: `package hooks

import (
	"sync"
	_ "unsafe"
)

//go:linkname getMu example.com/exptest/lib.otelcVar_mu
func getMu() sync.Mutex

func BeforeUse() {
	_ = getMu()
}
`,
			wantErr:   "signature mismatch",
			wantOwner: `hook package "example.com/exptest/hooks"`,
		},
		{
			name: "hook targeting unexposed otelcVar_ stub warns without failing setup",
			hookSrc: `package hooks

import (
	"sync"
	_ "unsafe"
)

//go:linkname getLegacy example.com/exptest/lib.otelcVar_missingVar
func getLegacy() *sync.Mutex

func BeforeUse() {}
`,
			wantWarn: "example.com/exptest/lib.otelcVar_missingVar",
		},
		{
			name: "hook package referencing otelcVar_ with compile error surfaces load failure",
			hookSrc: `package hooks

import _ "unsafe"

//go:linkname getMu example.com/exptest/lib.otelcVar_mu
func getMu() *UndefinedType
`,
			wantErr:   "loading hook package",
			wantOwner: `"example.com/exptest/hooks"`,
		},
		{
			name: "hook noescape on generated getter fails in setup",
			hookSrc: `package hooks

import (
	"sync"
	_ "unsafe"
)

//go:linkname getMu example.com/exptest/lib.otelcVar_mu
//go:noescape
func getMu() *sync.Mutex

func BeforeUse() {
	_ = getMu()
}
`,
			wantErr:   "which has a body",
			wantOwner: `hook package "example.com/exptest/hooks"`,
		},
		{
			name: "add_file bridge signature mismatch fails in setup",
			bridgeSrc: `//go:build ignore

package ignored

import _ "unsafe"

//go:linkname bridgeMu example.com/exptest/lib.otelcVar_mu
func bridgeMu() *int
`,
			wantErr: "signature mismatch",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			modDir := setupExposeVarsFixture(t)
			rulesDir := filepath.Join(modDir, "rules")
			writeFile(t, filepath.Join(rulesDir, "doc.go"), "package rules\n")

			libRS := rule.NewInstRuleSet("example.com/exptest/lib")
			libRS.PackageName = "lib"
			libRS.AddVarRule(&rule.InstVarRule{
				InstBaseRule: rule.InstBaseRule{Name: "expose_lib", Target: rule.NewTarget("example.com/exptest/lib")},
				Names:        []string{"defaultClient", "mu"},
			})

			if tt.hookSrc != "" {
				hooksDir := filepath.Join(modDir, "hooks")
				writeFile(t, filepath.Join(hooksDir, "hooks.go"), tt.hookSrc)
				libRS.AddFuncRule(filepath.Join(modDir, "lib", "lib.go"), &rule.InstFuncRule{
					InstBaseRule: rule.InstBaseRule{
						Name:   "hook_use",
						Target: rule.NewTarget("example.com/exptest/lib"),
					},
					Func:         "Use",
					Before:       "BeforeUse",
					Path:         "example.com/exptest/hooks",
					ResolvedPath: hooksDir,
				})
			}

			sets := []*rule.InstRuleSet{libRS}
			if tt.bridgeSrc != "" {
				writeFile(t, filepath.Join(rulesDir, "bridge.go"), tt.bridgeSrc)
				cmdRS := rule.NewInstRuleSet("example.com/exptest/cmd/a")
				cmdRS.PackageName = "main"
				cmdRS.AddFileRule(&rule.InstFileRule{
					InstBaseRule: rule.InstBaseRule{
						Name:   "add_bridge",
						Target: rule.NewTarget("example.com/exptest/cmd/a"),
					},
					File:         "bridge.go",
					Path:         "example.com/exptest/rules",
					ResolvedPath: rulesDir,
				})
				sets = append(sets, cmdRS)
			}

			var logBuf bytes.Buffer
			sp := &setupPhase{
				logger:     slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn})),
				buildFlags: []string{"-C", modDir},
			}
			err := sp.resolveAndValidateLinknames(t.Context(), sets, nil)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				if tt.wantOwner != "" {
					assert.Contains(t, err.Error(), tt.wantOwner)
				}
				return
			}
			require.NoError(t, err)
			if tt.wantWarn != "" {
				assert.Contains(t, logBuf.String(), "unexposed expose_vars symbol")
				assert.Contains(t, logBuf.String(), tt.wantWarn)
			}
		})
	}
}

func TestValidateExposeVars_MultipleMainBridges(t *testing.T) {
	t.Parallel()
	modDir := setupExposeVarsFixture(t)
	rulesDir := filepath.Join(modDir, "rules")
	writeFile(t, filepath.Join(rulesDir, "doc.go"), "package rules\n")
	writeFile(t, filepath.Join(rulesDir, "bridge_int.go"), `//go:build ignore

package ignored

import _ "unsafe"

//go:linkname getMainCount main.otelcVar_mainCount
func getMainCount() *int
`)
	writeFile(t, filepath.Join(rulesDir, "bridge_str.go"), `//go:build ignore

package ignored

import _ "unsafe"

//go:linkname getMainCount main.otelcVar_mainCount
func getMainCount() *string
`)

	mainA := filepath.Join(modDir, "cmd", "a", "main.go")
	mainB := filepath.Join(modDir, "cmd", "b", "main.go")
	allPkgs := []*packages.Package{
		{Name: "main", PkgPath: "example.com/exptest/cmd/a", GoFiles: []string{mainA}},
		{Name: "main", PkgPath: "example.com/exptest/cmd/b", GoFiles: []string{mainB}},
	}

	makeMainSets := func(bridgeA, bridgeB string) []*rule.InstRuleSet {
		rsA := rule.NewInstRuleSet("main")
		rsA.PackageName = "main"
		rsA.AddVarRule(&rule.InstVarRule{
			InstBaseRule: rule.InstBaseRule{Name: "expose_main_a", Target: rule.NewTarget("main")},
			Names:        []string{"mainCount"},
			TargetFile:   mainA,
		})
		if bridgeA != "" {
			rsA.AddFileRule(&rule.InstFileRule{
				InstBaseRule: rule.InstBaseRule{Name: "bridge_a", Target: rule.NewTarget("main")},
				File:         bridgeA,
				Path:         "example.com/exptest/rules",
				ResolvedPath: rulesDir,
			})
		}

		rsB := rule.NewInstRuleSet("main")
		rsB.PackageName = "main"
		rsB.AddVarRule(&rule.InstVarRule{
			InstBaseRule: rule.InstBaseRule{Name: "expose_main_b", Target: rule.NewTarget("main")},
			Names:        []string{"mainCount"},
			TargetFile:   mainB,
		})
		if bridgeB != "" {
			rsB.AddFileRule(&rule.InstFileRule{
				InstBaseRule: rule.InstBaseRule{Name: "bridge_b", Target: rule.NewTarget("main")},
				File:         bridgeB,
				Path:         "example.com/exptest/rules",
				ResolvedPath: rulesDir,
			})
		}
		return []*rule.InstRuleSet{rsA, rsB}
	}

	t.Run("matching per-main bridges succeed", func(t *testing.T) {
		t.Parallel()
		sp := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", modDir}}
		sets := makeMainSets("bridge_int.go", "bridge_str.go")
		require.NoError(t, sp.resolveAndValidateLinknames(t.Context(), sets, allPkgs))
	})

	t.Run("mismatched bridge in cmd/a fails", func(t *testing.T) {
		t.Parallel()
		sp := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", modDir}}
		err := sp.resolveAndValidateLinknames(t.Context(), makeMainSets("bridge_str.go", "bridge_str.go"), allPkgs)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "signature mismatch")
	})

	t.Run("mismatched bridge in cmd/b fails", func(t *testing.T) {
		t.Parallel()
		sp := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", modDir}}
		err := sp.resolveAndValidateLinknames(t.Context(), makeMainSets("bridge_int.go", "bridge_int.go"), allPkgs)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "signature mismatch")
	})

	t.Run("shared non-main library pulling incompatible main var fails", func(t *testing.T) {
		t.Parallel()
		sets := makeMainSets("", "")
		libRS := rule.NewInstRuleSet("example.com/exptest/lib")
		libRS.PackageName = "lib"
		libRS.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Name: "bridge_lib", Target: rule.NewTarget("example.com/exptest/lib")},
			File:         "bridge_int.go",
			Path:         "example.com/exptest/rules",
			ResolvedPath: rulesDir,
		})
		sets = append(sets, libRS)

		sp := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", modDir}}
		err := sp.resolveAndValidateLinknames(t.Context(), sets, allPkgs)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "signature mismatch")
	})
}

func TestValidateExposeVars_TestBinaryIsolation(t *testing.T) {
	t.Parallel()
	modDir := t.TempDir()
	writeFile(t, filepath.Join(modDir, "go.mod"), "module example.com/testiso\n\ngo 1.25.0\n")
	writeFile(t, filepath.Join(modDir, "svc", "svc.go"), "package svc\n\nvar prodVar int\n")
	writeFile(t, filepath.Join(modDir, "svc", "svc_test.go"), "package svc\n\nvar testOnly int\n")
	writeFile(t, filepath.Join(modDir, "svc", "svc_ext_test.go"), "package svc_test\n")
	writeFile(t, filepath.Join(modDir, "other", "other.go"), "package other\n")
	writeFile(t, filepath.Join(modDir, "other", "other_test.go"), "package other\n")

	rulesDir := filepath.Join(modDir, "rules")
	writeFile(t, filepath.Join(rulesDir, "doc.go"), "package rules\n")
	writeFile(t, filepath.Join(rulesDir, "pull.go"), `//go:build ignore

package ignored

import _ "unsafe"

//go:linkname getTestOnly example.com/testiso/svc.otelcVar_testOnly
func getTestOnly() *int
`)

	newTestExposeSet := func() *rule.InstRuleSet {
		rs := rule.NewInstRuleSet("example.com/testiso/svc")
		rs.PackageName = "svc"
		rs.IsTest = true
		rs.AddVarRule(&rule.InstVarRule{
			InstBaseRule: rule.InstBaseRule{Name: "expose_svc_test", Target: rule.NewTarget("example.com/testiso/svc")},
			Names:        []string{"testOnly"},
		})
		return rs
	}

	newBridgeSet := func(importPath, pkgName string, isTest bool) *rule.InstRuleSet {
		rs := rule.NewInstRuleSet(importPath)
		rs.PackageName = pkgName
		rs.IsTest = isTest
		rs.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Name: "pull_bridge", Target: rule.NewTarget(importPath)},
			File:         "pull.go",
			Path:         "example.com/testiso/rules",
			ResolvedPath: rulesDir,
		})
		return rs
	}

	t.Run("non-test pull of test-only exposed var is rejected", func(t *testing.T) {
		t.Parallel()
		sp := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", modDir}}
		sets := []*rule.InstRuleSet{
			newTestExposeSet(),
			newBridgeSet("example.com/testiso/other", "other", false),
		}
		err := sp.resolveAndValidateLinknames(t.Context(), sets, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not found")
	})

	t.Run("other package test pull of test-only exposed var is rejected", func(t *testing.T) {
		t.Parallel()
		sp := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", modDir}}
		sets := []*rule.InstRuleSet{
			newTestExposeSet(),
			newBridgeSet("example.com/testiso/other", "other", true),
		}
		err := sp.resolveAndValidateLinknames(t.Context(), sets, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not found")
	})

	t.Run("same package internal test pull is allowed", func(t *testing.T) {
		t.Parallel()
		sp := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", modDir}}
		sets := []*rule.InstRuleSet{
			newTestExposeSet(),
			newBridgeSet("example.com/testiso/svc", "svc", true),
		}
		require.NoError(t, sp.resolveAndValidateLinknames(t.Context(), sets, nil))
	})

	t.Run("same package external _test pull is allowed", func(t *testing.T) {
		t.Parallel()
		sp := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", modDir}}
		sets := []*rule.InstRuleSet{
			newTestExposeSet(),
			newBridgeSet("example.com/testiso/svc_test", "svc_test", true),
		}
		require.NoError(t, sp.resolveAndValidateLinknames(t.Context(), sets, nil))
	})
}

func TestValidateExposeVars_MainTestPackage(t *testing.T) {
	t.Parallel()
	modDir := t.TempDir()
	writeFile(t, filepath.Join(modDir, "go.mod"), "module example.com/maintest\n\ngo 1.25.0\n")
	mainFile := filepath.Join(modDir, "cmd", "a", "main.go")
	mainTestFile := filepath.Join(modDir, "cmd", "a", "main_test.go")
	writeFile(t, mainFile, `package main

var prodVal int

func main() {}
`)
	writeFile(t, mainTestFile, `package main

var (
	testOnlyVal int
	collVal     int
)

func otelcVar_collVal() {}
`)

	allPkgs := []*packages.Package{{
		Name:    "main",
		PkgPath: "example.com/maintest/cmd/a",
		GoFiles: []string{mainFile},
	}}

	t.Run("finds variable declared in main_test.go", func(t *testing.T) {
		t.Parallel()
		rs := rule.NewInstRuleSet("example.com/maintest/cmd/a")
		rs.PackageName = "main"
		rs.IsTest = true
		vr := &rule.InstVarRule{
			InstBaseRule: rule.InstBaseRule{
				Name:   "expose_main_test",
				Target: rule.NewTarget("example.com/maintest/cmd/a"),
			},
			Names:      []string{"testOnlyVal"},
			TargetFile: mainTestFile,
		}
		rs.AddVarRule(vr)

		sp := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", modDir}}
		require.NoError(t, sp.resolveAndValidateLinknames(t.Context(), []*rule.InstRuleSet{rs}, allPkgs))
		require.Len(t, vr.ResolvedVars, 1)
		assert.Equal(t, "int", vr.ResolvedVars[0].Type)
	})

	t.Run("catches collision with otelcVar_ declared in main_test.go", func(t *testing.T) {
		t.Parallel()
		rs := rule.NewInstRuleSet("example.com/maintest/cmd/a")
		rs.PackageName = "main"
		rs.IsTest = true
		rs.AddVarRule(&rule.InstVarRule{
			InstBaseRule: rule.InstBaseRule{
				Name:   "expose_main_coll",
				Target: rule.NewTarget("example.com/maintest/cmd/a"),
			},
			Names:      []string{"collVal"},
			TargetFile: mainTestFile,
		})

		sp := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", modDir}}
		err := sp.resolveAndValidateLinknames(t.Context(), []*rule.InstRuleSet{rs}, allPkgs)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "collides with an existing declaration")
	})
}

func TestValidateExposeVars_TestLocalTypesWithMethods(t *testing.T) {
	t.Parallel()
	modDir := t.TempDir()
	writeFile(t, filepath.Join(modDir, "go.mod"), "module example.com/testmethods\n\ngo 1.25.0\n")
	writeFile(t, filepath.Join(modDir, "svc", "svc.go"), `package svc

type Reader interface {
	Read()
}

type Service struct{}

var prodCounter int
`)
	writeFile(t, filepath.Join(modDir, "svc", "svc_test.go"), `package svc

func init() {}

func eq[T comparable](a, b T) bool { return a == b }

type fakeReader struct{}

func (*fakeReader) Read() {}

var _ Reader = (*fakeReader)(nil)

type genericBox[K comparable, V any] struct{}

func (*genericBox[K, V]) Get(k K) V {
	var zero V
	return zero
}

var _ interface{ Get(string) int } = (*genericBox[string, int])(nil)

func (*Service) testHelper() {}

type helperIface interface {
	testHelper()
}

var _ helperIface = (*Service)(nil)
`)

	t.Run("exposes prod var under go test with _test.go methods on prod types", func(t *testing.T) {
		t.Parallel()
		rs := rule.NewInstRuleSet("example.com/testmethods/svc")
		rs.PackageName = "svc"
		rs.IsTest = true
		vr := &rule.InstVarRule{
			InstBaseRule: rule.InstBaseRule{Name: "expose_prod", Target: rule.NewTarget("example.com/testmethods/svc")},
			Names:        []string{"prodCounter"},
		}
		rs.AddVarRule(vr)

		sp := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", modDir}}
		require.NoError(t, sp.resolveAndValidateLinknames(t.Context(), []*rule.InstRuleSet{rs}, nil))
		require.Len(t, vr.ResolvedVars, 1)
		assert.Equal(t, "int", vr.ResolvedVars[0].Type)
	})
}

func TestValidateExposeVars_AvoidsPackageScopeImportAliasShadowing(t *testing.T) {
	t.Parallel()
	modDir := t.TempDir()
	writeFile(t, filepath.Join(modDir, "go.mod"), "module example.com/aliasshadow\n\ngo 1.25.0\n")
	writeFile(t, filepath.Join(modDir, "pkg", "pkg.go"), `package pkg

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
`)

	t.Run("skips otelcVarImp0 and allocates unique aliases across vars", func(t *testing.T) {
		t.Parallel()
		rs := rule.NewInstRuleSet("example.com/aliasshadow/pkg")
		rs.PackageName = "pkg"
		vr := &rule.InstVarRule{
			InstBaseRule: rule.InstBaseRule{
				Name:   "expose_shadow",
				Target: rule.NewTarget("example.com/aliasshadow/pkg"),
			},
			Names: []string{"x", "mu", "d"},
		}
		rs.AddVarRule(vr)

		sp := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", modDir}}
		require.NoError(t, sp.resolveAndValidateLinknames(t.Context(), []*rule.InstRuleSet{rs}, nil))
		require.Len(t, vr.ResolvedVars, 3)
		assert.Equal(t, "PublicAlias", vr.ResolvedVars[0].Type)
		assert.Equal(t, "otelcVarImp1.Mutex", vr.ResolvedVars[1].Type)
		assert.Equal(t, map[string]string{"otelcVarImp1": "sync"}, vr.ResolvedVars[1].Imports)
		assert.Equal(t, "otelcVarImp2.Duration", vr.ResolvedVars[2].Type)
		assert.Equal(t, map[string]string{"otelcVarImp2": "time"}, vr.ResolvedVars[2].Imports)
	})
}

func TestValidateExposeVars_TestOnlyGetterWrongHookSignatureFailsSetup(t *testing.T) {
	t.Parallel()
	modDir := t.TempDir()
	writeFile(t, filepath.Join(modDir, "go.mod"), "module example.com/testonlyhook\n\ngo 1.25.0\n")
	libFile := filepath.Join(modDir, "lib", "lib.go")
	libTestFile := filepath.Join(modDir, "lib", "lib_test.go")
	hooksDir := filepath.Join(modDir, "hooks")
	writeFile(t, libFile, `package lib

func Run() {}
`)
	writeFile(t, libTestFile, `package lib

var testOnlyCount int
`)
	writeFile(t, filepath.Join(hooksDir, "hooks.go"), `package hooks

import _ "unsafe"

//go:linkname getTestOnlyCount example.com/testonlyhook/lib.otelcVar_testOnlyCount
func getTestOnlyCount() *string

func BeforeRun() { _ = getTestOnlyCount() }
`)

	t.Run("wrong-signature hook stub targeting test-only getter fails setup", func(t *testing.T) {
		t.Parallel()
		rs := rule.NewInstRuleSet("example.com/testonlyhook/lib")
		rs.PackageName = "lib"
		rs.IsTest = true
		rs.AddVarRule(&rule.InstVarRule{
			InstBaseRule: rule.InstBaseRule{
				Name:   "expose_test_only",
				Target: rule.NewTarget("example.com/testonlyhook/lib"),
			},
			Names:      []string{"testOnlyCount"},
			TargetFile: libTestFile,
		})
		rs.AddFuncRule(libFile, &rule.InstFuncRule{
			InstBaseRule: rule.InstBaseRule{
				Name:   "hook_run",
				Target: rule.NewTarget("example.com/testonlyhook/lib"),
			},
			Func:         "Run",
			Before:       "BeforeRun",
			Path:         "example.com/testonlyhook/hooks",
			ResolvedPath: hooksDir,
		})

		sp := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", modDir}}
		err := sp.resolveAndValidateLinknames(t.Context(), []*rule.InstRuleSet{rs}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "signature mismatch")
	})
}

func TestValidateExposeVars_MultipleMainPackagesSameVarType(t *testing.T) {
	t.Parallel()
	modDir := t.TempDir()
	writeFile(t, filepath.Join(modDir, "go.mod"), "module example.com/multimainsame\n\ngo 1.25.0\n")
	mainA := filepath.Join(modDir, "cmd", "a", "main.go")
	mainB := filepath.Join(modDir, "cmd", "b", "main.go")
	hooksDir := filepath.Join(modDir, "hooks")
	writeFile(t, mainA, `package main

var sharedCount = 1

func main() {}
`)
	writeFile(t, mainB, `package main

var sharedCount = 2

func main() {}
`)
	writeFile(t, filepath.Join(hooksDir, "hooks.go"), `package hooks

import _ "unsafe"

//go:linkname getSharedCount main.otelcVar_sharedCount
func getSharedCount() *int

func BeforeMain() { _ = getSharedCount() }
`)

	t.Run("hook validates against multiple main packages exposing same var with same type", func(t *testing.T) {
		t.Parallel()
		rsA := rule.NewInstRuleSet("main")
		rsA.PackageName = "main"
		vrA := &rule.InstVarRule{
			InstBaseRule: rule.InstBaseRule{Name: "expose_main_a", Target: rule.NewTarget("main")},
			Names:        []string{"sharedCount"},
			TargetFile:   mainA,
		}
		rsA.AddVarRule(vrA)
		rsA.AddFuncRule(mainA, &rule.InstFuncRule{
			InstBaseRule: rule.InstBaseRule{Name: "hook_main_a", Target: rule.NewTarget("main")},
			Func:         "main",
			Before:       "BeforeMain",
			Path:         "example.com/multimainsame/hooks",
			ResolvedPath: hooksDir,
		})

		rsB := rule.NewInstRuleSet("main")
		rsB.PackageName = "main"
		vrB := &rule.InstVarRule{
			InstBaseRule: rule.InstBaseRule{Name: "expose_main_b", Target: rule.NewTarget("main")},
			Names:        []string{"sharedCount"},
			TargetFile:   mainB,
		}
		rsB.AddVarRule(vrB)

		allPkgs := []*packages.Package{
			{Name: "main", PkgPath: "example.com/multimainsame/cmd/a", GoFiles: []string{mainA}},
			{Name: "main", PkgPath: "example.com/multimainsame/cmd/b", GoFiles: []string{mainB}},
		}

		sp := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", modDir}}
		require.NoError(t, sp.resolveAndValidateLinknames(t.Context(), []*rule.InstRuleSet{rsA, rsB}, allPkgs))
		require.Len(t, vrA.ResolvedVars, 1)
		assert.Equal(t, "int", vrA.ResolvedVars[0].Type)
		require.Len(t, vrB.ResolvedVars, 1)
		assert.Equal(t, "int", vrB.ResolvedVars[0].Type)
	})
}

func TestValidateExposeVars_TestOnlyVarWithProductionNamedType(t *testing.T) {
	modDir := t.TempDir()
	writeFile(t, filepath.Join(modDir, "go.mod"), "module example.com/testprodtype\n\ngo 1.25.0\n")
	libFile := filepath.Join(modDir, "lib", "lib.go")
	libTestFile := filepath.Join(modDir, "lib", "lib_test.go")
	hooksDir := filepath.Join(modDir, "hooks")
	writeFile(t, libFile, `package lib

type Client struct {
	ID int
}

func Run() {}
`)
	writeFile(t, libTestFile, `package lib

var testClient *Client
`)

	newRuleSet := func() *rule.InstRuleSet {
		rs := rule.NewInstRuleSet("example.com/testprodtype/lib")
		rs.PackageName = "lib"
		rs.IsTest = true
		rs.AddVarRule(&rule.InstVarRule{
			InstBaseRule: rule.InstBaseRule{
				Name:   "expose_test_client",
				Target: rule.NewTarget("example.com/testprodtype/lib"),
			},
			Names:      []string{"testClient"},
			TargetFile: libTestFile,
		})
		rs.AddFuncRule(libFile, &rule.InstFuncRule{
			InstBaseRule: rule.InstBaseRule{
				Name:   "hook_run",
				Target: rule.NewTarget("example.com/testprodtype/lib"),
			},
			Func:         "Run",
			Before:       "BeforeRun",
			Path:         "example.com/testprodtype/hooks",
			ResolvedPath: hooksDir,
		})
		return rs
	}

	t.Run("matching hook stub for test-only var referencing production named type passes setup", func(t *testing.T) {
		writeFile(t, filepath.Join(hooksDir, "hooks.go"), `package hooks

import (
	_ "unsafe"

	"example.com/testprodtype/lib"
)

//go:linkname getTestClient example.com/testprodtype/lib.otelcVar_testClient
func getTestClient() **lib.Client

func BeforeRun() { _ = getTestClient() }
`)

		sp := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", modDir}}
		require.NoError(t, sp.resolveAndValidateLinknames(t.Context(), []*rule.InstRuleSet{newRuleSet()}, nil))
	})

	t.Run("mismatched hook stub for test-only var referencing production named type fails setup", func(t *testing.T) {
		writeFile(t, filepath.Join(hooksDir, "hooks.go"), `package hooks

import (
	_ "unsafe"

	"example.com/testprodtype/lib"
)

//go:linkname getTestClient example.com/testprodtype/lib.otelcVar_testClient
func getTestClient() *lib.Client

func BeforeRun() { _ = getTestClient() }
`)

		sp := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", modDir}}
		err := sp.resolveAndValidateLinknames(t.Context(), []*rule.InstRuleSet{newRuleSet()}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "signature mismatch")
	})
}

func TestValidateExposeVars_InternalPackageHookAccess(t *testing.T) {
	t.Parallel()

	modDir := t.TempDir()
	writeFile(t, filepath.Join(modDir, "go.mod"), "module example.com/intaccess\n\ngo 1.25.0\n")

	privFile := filepath.Join(modDir, "lib", "internal", "priv", "priv.go")
	writeFile(t, privFile, `package priv

type Hidden struct {
	V int
}
`)
	libFile := filepath.Join(modDir, "lib", "lib.go")
	writeFile(t, libFile, `package lib

import "example.com/intaccess/lib/internal/priv"

var internalVal priv.Hidden

func Run() {}
`)
	svcFile := filepath.Join(modDir, "internal", "svc", "svc.go")
	writeFile(t, svcFile, `package svc

type State struct {
	Ready bool
}

var defaultState State

func Serve() {}
`)

	insideLibHookDir := filepath.Join(modDir, "lib", "hooks")
	writeFile(t, filepath.Join(insideLibHookDir, "hooks.go"), `package hooks

import (
	_ "unsafe"

	"example.com/intaccess/lib/internal/priv"
)

//go:linkname getInternalVal example.com/intaccess/lib.otelcVar_internalVal
func getInternalVal() *priv.Hidden

func BeforeRun() { _ = getInternalVal() }
`)

	insideModHookDir := filepath.Join(modDir, "hooks")
	writeFile(t, filepath.Join(insideModHookDir, "hooks.go"), `package hooks

import (
	_ "unsafe"

	"example.com/intaccess/internal/svc"
)

//go:linkname getDefaultState example.com/intaccess/internal/svc.otelcVar_defaultState
func getDefaultState() *svc.State

func BeforeServe() { _ = getDefaultState() }
`)

	outsideLibHookDir := filepath.Join(modDir, "outsidehooks")
	writeFile(t, filepath.Join(outsideLibHookDir, "hooks.go"), `package outsidehooks

import _ "unsafe"

//go:linkname getInternalVal example.com/intaccess/lib.otelcVar_internalVal
func getInternalVal() *struct{ V int }

func BeforeRun() { _ = getInternalVal() }
`)

	t.Run("hook inside lib internal tree is accepted", func(t *testing.T) {
		t.Parallel()
		rs := rule.NewInstRuleSet("example.com/intaccess/lib")
		vr := &rule.InstVarRule{
			InstBaseRule: rule.InstBaseRule{Name: "expose_priv", Target: rule.NewTarget("example.com/intaccess/lib")},
			Names:        []string{"internalVal"},
			TargetFile:   libFile,
		}
		rs.AddVarRule(vr)
		rs.AddFuncRule(libFile, &rule.InstFuncRule{
			InstBaseRule: rule.InstBaseRule{Name: "hook_run", Target: rule.NewTarget("example.com/intaccess/lib")},
			Func:         "Run",
			Before:       "BeforeRun",
			Path:         "example.com/intaccess/lib/hooks",
			ResolvedPath: insideLibHookDir,
		})

		sp := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", modDir}}
		require.NoError(t, sp.resolveAndValidateLinknames(t.Context(), []*rule.InstRuleSet{rs}, nil))
		require.Len(t, vr.ResolvedVars, 1)
		assert.Equal(t, "otelcVarImp0.Hidden", vr.ResolvedVars[0].Type)
	})

	t.Run("hook inside module internal tree is accepted for internal target", func(t *testing.T) {
		t.Parallel()
		rs := rule.NewInstRuleSet("example.com/intaccess/internal/svc")
		vr := &rule.InstVarRule{
			InstBaseRule: rule.InstBaseRule{
				Name:   "expose_svc",
				Target: rule.NewTarget("example.com/intaccess/internal/svc"),
			},
			Names:      []string{"defaultState"},
			TargetFile: svcFile,
		}
		rs.AddVarRule(vr)
		rs.AddFuncRule(svcFile, &rule.InstFuncRule{
			InstBaseRule: rule.InstBaseRule{
				Name:   "hook_serve",
				Target: rule.NewTarget("example.com/intaccess/internal/svc"),
			},
			Func:         "Serve",
			Before:       "BeforeServe",
			Path:         "example.com/intaccess/hooks",
			ResolvedPath: insideModHookDir,
		})

		sp := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", modDir}}
		require.NoError(t, sp.resolveAndValidateLinknames(t.Context(), []*rule.InstRuleSet{rs}, nil))
		require.Len(t, vr.ResolvedVars, 1)
		assert.Equal(t, "State", vr.ResolvedVars[0].Type)
	})

	t.Run("hook outside lib internal tree is rejected", func(t *testing.T) {
		t.Parallel()
		rs := rule.NewInstRuleSet("example.com/intaccess/lib")
		rs.AddVarRule(&rule.InstVarRule{
			InstBaseRule: rule.InstBaseRule{Name: "expose_priv", Target: rule.NewTarget("example.com/intaccess/lib")},
			Names:        []string{"internalVal"},
			TargetFile:   libFile,
		})
		rs.AddFuncRule(libFile, &rule.InstFuncRule{
			InstBaseRule: rule.InstBaseRule{Name: "hook_run", Target: rule.NewTarget("example.com/intaccess/lib")},
			Func:         "Run",
			Before:       "BeforeRun",
			Path:         "example.com/intaccess/outsidehooks",
			ResolvedPath: outsideLibHookDir,
		})

		sp := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", modDir}}
		err := sp.resolveAndValidateLinknames(t.Context(), []*rule.InstRuleSet{rs}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), `is not importable by hook "example.com/intaccess/outsidehooks"`)
	})
}

func TestCheckExposedVarTypeVisible_VendoredAndCompositeShapes(t *testing.T) {
	t.Parallel()

	vendorPkg := types.NewPackage("example.com/app/vendor/example.com/dep", "dep")
	vendorType := types.NewNamed(
		types.NewTypeName(token.NoPos, vendorPkg, "Client", nil),
		types.NewStruct(nil, nil),
		nil,
	)

	err := checkExposedVarTypeVisible(vendorType, []string{"example.com/app/hooks"}, make(map[types.Type]bool))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "vendored package")

	topVendorPkg := types.NewPackage("vendor/golang.org/x/net/http2", "http2")
	topVendorType := types.NewNamed(
		types.NewTypeName(token.NoPos, topVendorPkg, "Frame", nil),
		types.NewStruct(nil, nil),
		nil,
	)
	err = checkExposedVarTypeVisible(types.NewSlice(topVendorType), nil, make(map[types.Type]bool))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "vendored package")

	vendorAlias := types.NewAlias(
		types.NewTypeName(token.NoPos, vendorPkg, "IntAlias", nil),
		types.Typ[types.Int],
	)
	require.NoError(
		t,
		checkExposedVarTypeVisible(types.NewMap(types.Typ[types.String], vendorAlias), nil, make(map[types.Type]bool)),
	)
	resolver := &varSpecResolver{
		targetPkg:   types.NewPackage("example.com/app/lib", "lib"),
		typeCtx:     types.NewContext(),
		avoidNames:  make(map[string]bool),
		aliasByPath: make(map[string]string),
	}
	rv, err := resolver.resolveVarSpec(
		"expose_test",
		"example.com/app/lib",
		"m",
		types.NewMap(types.Typ[types.String], vendorAlias),
		nil,
	)
	require.NoError(t, err)
	assert.Equal(t, "map[string]int", rv.Type)
	assert.Empty(t, rv.Imports)
}

func TestValidateExposeVars_WithImplementsStructRuleAndNoAddFileLinknames(t *testing.T) {
	t.Parallel()

	modDir := t.TempDir()
	writeFile(t, filepath.Join(modDir, "go.mod"), "module example.com/implexpose\n\ngo 1.25.0\n")
	libFile := filepath.Join(modDir, "lib", "lib.go")
	writeFile(t, libFile, `package lib

type Resource struct{}

func (*Resource) Close() error { return nil }

var counter int
`)

	rs := rule.NewInstRuleSet("example.com/implexpose/lib")
	vr := &rule.InstVarRule{
		InstBaseRule: rule.InstBaseRule{
			Name:   "expose_counter",
			Target: rule.NewTarget("example.com/implexpose/lib"),
		},
		Names:      []string{"counter"},
		TargetFile: libFile,
	}
	rs.AddVarRule(vr)
	rs.AddStructRule(libFile, &rule.InstStructRule{
		InstBaseRule: rule.InstBaseRule{
			Name:   "struct_closer",
			Target: rule.NewTarget("example.com/implexpose/lib"),
		},
		Struct: rule.StructSelector{Implements: "io.Closer"},
		NewField: []*rule.InstStructField{
			{Name: "otelState", Type: "int", Accessors: true},
		},
	})

	sp := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", modDir}}
	require.NoError(t, sp.resolveAndValidateLinknames(t.Context(), []*rule.InstRuleSet{rs}, nil))
	require.Len(t, vr.ResolvedVars, 1)
	assert.Equal(t, "int", vr.ResolvedVars[0].Type)
}

func TestValidateExposeVars_PercentEncodedDottedPackagePuller(t *testing.T) {
	t.Parallel()

	modDir := t.TempDir()
	writeFile(t, filepath.Join(modDir, "go.mod"), "module example.com/dotpkg\n\ngo 1.25.0\n")
	writeFile(t, filepath.Join(modDir, "lib.v2", "internal", "priv", "priv.go"), `package priv

type Hidden struct {
	V int
}
`)
	libFile := filepath.Join(modDir, "lib.v2", "lib.go")
	writeFile(t, libFile, `package lib

import "example.com/dotpkg/lib.v2/internal/priv"

var internalVal priv.Hidden

func Run() {}
`)
	hookDir := filepath.Join(modDir, "lib.v2", "hooks")
	writeFile(t, filepath.Join(hookDir, "hooks.go"), `package hooks

import (
	_ "unsafe"

	"example.com/dotpkg/lib.v2/internal/priv"
)

//go:linkname getInternalVal example.com/dotpkg/lib%2ev2.otelcVar_internalVal
func getInternalVal() *priv.Hidden

func BeforeRun() { _ = getInternalVal() }
`)

	rs := rule.NewInstRuleSet("example.com/dotpkg/lib.v2")
	vr := &rule.InstVarRule{
		InstBaseRule: rule.InstBaseRule{
			Name:   "expose_dotted",
			Target: rule.NewTarget("example.com/dotpkg/lib.v2"),
		},
		Names:      []string{"internalVal"},
		TargetFile: libFile,
	}
	rs.AddVarRule(vr)
	rs.AddFuncRule(libFile, &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{
			Name:   "hook_run",
			Target: rule.NewTarget("example.com/dotpkg/lib.v2"),
		},
		Func:         "Run",
		Before:       "BeforeRun",
		Path:         "example.com/dotpkg/lib.v2/hooks",
		ResolvedPath: hookDir,
	})

	sp := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", modDir}}
	require.NoError(t, sp.resolveAndValidateLinknames(t.Context(), []*rule.InstRuleSet{rs}, nil))
	require.Len(t, vr.ResolvedVars, 1)
	assert.Equal(t, "otelcVarImp0.Hidden", vr.ResolvedVars[0].Type)
}
