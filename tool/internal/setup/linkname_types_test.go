// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package setup

import (
	goast "go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/tool/internal/rule"
)

const opaqueHooksSource = `package hooks

import "unsafe"

type secretState struct {
	count   int32
	enabled bool
}

type node struct {
	val  int
	next *node
}

type embeddedBase struct {
	id int64
}

type derivedState struct {
	embeddedBase
	tag string
}

type statePtr *secretState

var SecretPtr = &secretState{count: 3, enabled: true}
var SecretState = secretState{count: 5, enabled: true}
var SharedInt = 42

func ReadSecretPtr(s *secretState) int32 { return s.count }
func ReadSecretPtrAlias(s statePtr) int32 { return s.count }
func ReadSecretValue(s secretState) bool { return s.enabled }
func ReadNode(n *node) int { return n.val }
func ReadDerived(d derivedState) string { return d.tag }
func TakeRaw(p unsafe.Pointer) uintptr { return uintptr(p) }
func UseReader(r interface{ Read([]byte) (int, error) }) {}
`

type linknameImporterFuncAdapter func(string) (*types.Package, error)

func (f linknameImporterFuncAdapter) Import(path string) (*types.Package, error) {
	return f(path)
}

func checkLinknameSnippet(t *testing.T, hooksPkg *types.Package, sizes types.Sizes, src string) error {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "bridge.go", src, parser.ParseComments)
	require.NoError(t, err)
	cfg := types.Config{
		Sizes: sizes,
		Importer: linknameImporterFuncAdapter(func(path string) (*types.Package, error) {
			if path == unsafePackageName {
				return types.Unsafe, nil
			}
			if path == hooksPkg.Path() {
				return hooksPkg, nil
			}
			return importer.Default().Import(path)
		}),
	}
	bridgePkg, err := cfg.Check("example.com/linktest/rules", fset, []*goast.File{file}, nil)
	require.NoError(t, err)
	dirs := parseFileLinknameDirectives(file)
	for _, dir := range dirs.twoArg {
		bridgeObj := bridgePkg.Scope().Lookup(dir.localName)
		require.NotNil(t, bridgeObj)
		targetObj := hooksPkg.Scope().Lookup(dir.target.sym)
		require.NotNil(t, targetObj)
		kind := linknameVar
		if _, isFunc := bridgeObj.(*types.Func); isFunc {
			kind = linknameFunc
		}
		ch := &linknameCheck{
			ruleName:   "structural_rule",
			sourceFile: "bridge.go",
			line:       fset.Position(bridgeObj.Pos()).Line,
			localName:  dir.localName,
			target:     dir.target,
			kind:       kind,
		}
		if checkErr := checkObjectKindAndType(ch, bridgeObj, targetObj, sizes); checkErr != nil {
			return checkErr
		}
	}
	return nil
}

func TestLinknameTypesMatch_StructuralAndUnsafePointer(t *testing.T) {
	t.Parallel()

	fset := token.NewFileSet()
	hooksFile, err := parser.ParseFile(fset, "opaque.go", opaqueHooksSource, 0)
	require.NoError(t, err)
	sizes := types.SizesFor("gc", "amd64")
	hooksPkg, err := (&types.Config{
		Sizes:    sizes,
		Importer: importer.Default(),
	}).Check("example.com/linktest/hooks", fset, []*goast.File{hooksFile}, nil)
	require.NoError(t, err)

	tests := []struct {
		name    string
		source  string
		wantErr string
	}{
		{
			name: "local unsafe.Pointer matches unexported pointer func, var, and defined ptr",
			source: `//go:build ignore

package ignored

import "unsafe"

//go:linkname readPtr example.com/linktest/hooks.ReadSecretPtr
func readPtr(s unsafe.Pointer) int32

//go:linkname readPtrAlias example.com/linktest/hooks.ReadSecretPtrAlias
func readPtrAlias(s unsafe.Pointer) int32

//go:linkname secretPtr example.com/linktest/hooks.SecretPtr
var secretPtr unsafe.Pointer
`,
		},
		{
			name: "structural named and anonymous structs match across packages including embedded and blank padding",
			source: `//go:build ignore

package ignored

import "unsafe"

type mirrorState struct {
	count   int32
	enabled bool
}

type mirrorBase struct {
	id int64
}

type mirrorDerived struct {
	mirrorBase
	tag string
}

type mirrorNode struct {
	val  int
	next *mirrorNode
}

//go:linkname secretVal example.com/linktest/hooks.SecretState
var secretVal struct {
	_       int32
	enabled bool
}

//go:linkname readVal example.com/linktest/hooks.ReadSecretValue
func readVal(s mirrorState) bool

//go:linkname readDerived example.com/linktest/hooks.ReadDerived
func readDerived(d mirrorDerived) string

//go:linkname readNode example.com/linktest/hooks.ReadNode
func readNode(n *mirrorNode) int

func use() { _ = unsafe.Pointer(nil) }
`,
		},
		{
			name: "recursive struct cycle still detects mismatched field types",
			source: `//go:build ignore

package ignored

import _ "unsafe"

type badNode struct {
	val  string
	next *badNode
}

//go:linkname readNode example.com/linktest/hooks.ReadNode
func readNode(n *badNode) int
`,
			wantErr: "signature mismatch",
		},
		{
			name: "unsafe.Pointer does not match non-pointer uintptr or int",
			source: `//go:build ignore

package ignored

import "unsafe"

//go:linkname takeRaw example.com/linktest/hooks.TakeRaw
func takeRaw(p unsafe.Pointer) unsafe.Pointer
`,
			wantErr: "signature mismatch",
		},
		{
			name: "typed pointer on local side cannot match unsafe.Pointer target",
			source: `//go:build ignore

package ignored

import _ "unsafe"

//go:linkname takeRaw example.com/linktest/hooks.TakeRaw
func takeRaw(p *int) uintptr
`,
			wantErr: "signature mismatch",
		},
		{
			name: "typed pointer to wrong struct still fails element check",
			source: `//go:build ignore

package ignored

import _ "unsafe"

type wrongState struct {
	count   int64
	enabled bool
}

//go:linkname readPtr example.com/linktest/hooks.ReadSecretPtr
func readPtr(s *wrongState) int32
`,
			wantErr: "signature mismatch",
		},
		{
			name: "swapped struct field names fail compatibility check",
			source: `//go:build ignore

package ignored

import _ "unsafe"

type swappedState struct {
	enabled bool
	count   int32
}

//go:linkname readVal example.com/linktest/hooks.ReadSecretValue
func readVal(s swappedState) bool
`,
			wantErr: "signature mismatch",
		},
		{
			name: "same-typed swapped struct field names fail check",
			source: `//go:build ignore

package ignored

import _ "unsafe"

type wrongFieldOrder struct {
	enabled int32
	count   bool
}

//go:linkname readVal example.com/linktest/hooks.ReadSecretValue
func readVal(s wrongFieldOrder) bool
`,
			wantErr: "signature mismatch",
		},
		{
			name: "equivalent exported interface matches across packages",
			source: `//go:build ignore

package ignored

import _ "unsafe"

type localReader interface {
	Read(p []byte) (n int, err error)
}

//go:linkname useReader example.com/linktest/hooks.UseReader
func useReader(r localReader)
`,
		},
		{
			name: "mismatched interface method name fails check",
			source: `//go:build ignore

package ignored

import _ "unsafe"

type localWriter interface {
	Write(p []byte) (n int, err error)
}

//go:linkname useReader example.com/linktest/hooks.UseReader
func useReader(r localWriter)
`,
			wantErr: "signature mismatch",
		},
		{
			name: "var unsafe.Pointer targeting non-pointer var fails check",
			source: `//go:build ignore

package ignored

import "unsafe"

//go:linkname shared example.com/linktest/hooks.SharedInt
var shared unsafe.Pointer
`,
			wantErr: "signature mismatch",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			gotErr := checkLinknameSnippet(t, hooksPkg, sizes, tt.source)
			if tt.wantErr == "" {
				require.NoError(t, gotErr)
				return
			}
			require.Error(t, gotErr)
			assert.Contains(t, gotErr.Error(), tt.wantErr)
		})
	}

	t.Run("validateAddFileLinknames end-to-end with structural bridges", func(t *testing.T) {
		t.Parallel()

		f := setupLinknameFixture(t)
		writeFile(t, filepath.Join(f.modDir, "hooks", "opaque.go"), opaqueHooksSource)

		writeFile(t, filepath.Join(f.rulesDir, "valid.go"), `//go:build ignore

package ignored

import "unsafe"

type mirrorState struct {
	count   int32
	enabled bool
}

//go:linkname secretPtr example.com/linktest/hooks.SecretPtr
var secretPtr unsafe.Pointer

//go:linkname readPtr example.com/linktest/hooks.ReadSecretPtr
func readPtr(s unsafe.Pointer) int32

//go:linkname readVal example.com/linktest/hooks.ReadSecretValue
func readVal(s mirrorState) bool
`)
		validRS := rule.NewInstRuleSet("example.com/linktest/app")
		validRS.PackageName = "app"
		validRS.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Name: "structural_rule", Target: rule.NewTarget("**")},
			File:         "valid.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})
		sp := &setupPhase{
			logger:     slog.New(slog.DiscardHandler),
			buildFlags: []string{"-C", f.modDir},
		}
		require.NoError(t, sp.resolveAndValidateLinknames(t.Context(), []*rule.InstRuleSet{validRS}, nil))

		writeFile(t, filepath.Join(f.rulesDir, "invalid.go"), `//go:build ignore

package ignored

import _ "unsafe"

type wrongState struct {
	count   int64
	enabled bool
}

//go:linkname badPtr example.com/linktest/hooks.ReadSecretPtr
func badPtr(s *wrongState) int32
`)
		invalidRS := rule.NewInstRuleSet("example.com/linktest/app")
		invalidRS.PackageName = "app"
		invalidRS.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Name: "structural_rule", Target: rule.NewTarget("**")},
			File:         "invalid.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})
		invalidErr := sp.resolveAndValidateLinknames(t.Context(), []*rule.InstRuleSet{invalidRS}, nil)
		require.Error(t, invalidErr)
		assert.Contains(t, invalidErr.Error(), "signature mismatch")
	})
}

func TestLinknameTypesMatch_NilAndCompositeEdges(t *testing.T) {
	t.Parallel()

	sizes := types.SizesFor("gc", "amd64")

	assert.False(t, linknameTypesMatch(nil, types.Typ[types.Int], sizes))
	assert.False(t, linknameTypesMatch(types.Typ[types.Int], nil, sizes))

	intPtr := types.NewPointer(types.Typ[types.Int])
	strPtr := types.NewPointer(types.Typ[types.String])
	assert.True(t, linknameTypesMatch(types.Typ[types.UnsafePointer], intPtr, sizes))
	assert.True(t, linknameTypesMatch(
		types.NewPointer(types.Typ[types.UnsafePointer]),
		types.NewPointer(intPtr),
		sizes,
	))
	assert.False(t, linknameTypesMatch(intPtr, strPtr, sizes))
	assert.False(t, linknameTypesMatch(types.Typ[types.Uintptr], intPtr, sizes))

	assert.True(t, linknameTypesMatch(
		types.NewArray(types.Typ[types.Byte], 4),
		types.NewArray(types.Typ[types.Uint8], 4),
		sizes,
	))
	assert.False(t, linknameTypesMatch(
		types.NewArray(types.Typ[types.Byte], 4),
		types.NewArray(types.Typ[types.Byte], 8),
		sizes,
	))

	assert.True(t, linknameTypesMatch(
		types.NewChan(types.SendOnly, types.Typ[types.Int]),
		types.NewChan(types.SendOnly, types.Typ[types.Int]),
		sizes,
	))
	assert.False(t, linknameTypesMatch(
		types.NewChan(types.SendOnly, types.Typ[types.Int]),
		types.NewChan(types.SendRecv, types.Typ[types.Int]),
		sizes,
	))
	assert.True(t, linknameTypesMatch(
		types.NewMap(types.Typ[types.String], types.Typ[types.UnsafePointer]),
		types.NewMap(types.Typ[types.String], intPtr),
		sizes,
	))

	assert.True(t, linknameTypesMatch(
		types.NewSlice(types.Typ[types.UnsafePointer]),
		types.NewSlice(intPtr),
		sizes,
	))
	assert.False(t, linknameTypesMatch(
		types.NewSlice(types.Typ[types.Int]),
		types.NewSlice(types.Typ[types.String]),
		sizes,
	))

	emptyA := types.NewStruct(nil, nil)
	emptyB := types.NewStruct(nil, nil)
	assert.True(t, linknameTypesMatch(emptyA, emptyB, sizes))
	ptrWrapA := types.NewStruct([]*types.Var{types.NewField(0, nil, "p", types.Typ[types.UnsafePointer], false)}, nil)
	ptrWrapB := types.NewStruct([]*types.Var{types.NewField(0, nil, "p", intPtr, false)}, nil)
	assert.True(t, linknameTypesMatch(ptrWrapA, ptrWrapB, nil))

	intWrap := types.NewStruct([]*types.Var{types.NewField(0, nil, "v", types.Typ[types.Int], false)}, nil)
	uintWrap := types.NewStruct([]*types.Var{types.NewField(0, nil, "v", types.Typ[types.Uint], false)}, nil)
	assert.False(t, linknameTypesMatch(intWrap, uintWrap, sizes))

	assert.NotNil(t, linknameTypesSizes(nil))

	oneField := types.NewStruct([]*types.Var{types.NewField(0, nil, "a", types.Typ[types.Int], false)}, nil)
	twoFields := types.NewStruct([]*types.Var{
		types.NewField(0, nil, "a", types.Typ[types.Int], false),
		types.NewField(0, nil, "b", types.Typ[types.String], false),
	}, nil)
	assert.False(t, linknameTypesMatch(oneField, twoFields, sizes))

	pkgA := types.NewPackage("example.com/a", "a")
	pkgB := types.NewPackage("example.com/b", "b")
	unexpA := types.NewInterfaceType([]*types.Func{
		types.NewFunc(0, pkgA, "hidden", types.NewSignatureType(nil, nil, nil, nil, nil, false)),
	}, nil)
	unexpB := types.NewInterfaceType([]*types.Func{
		types.NewFunc(0, pkgB, "hidden", types.NewSignatureType(nil, nil, nil, nil, nil, false)),
	}, nil)
	unexpA.Complete()
	unexpB.Complete()
	assert.False(t, linknameTypesMatch(unexpA, unexpB, sizes))

	readNoArg := types.NewInterfaceType([]*types.Func{
		types.NewFunc(0, pkgA, "Read", types.NewSignatureType(nil, nil, nil, nil, nil, false)),
	}, nil)
	readIntArg := types.NewInterfaceType([]*types.Func{
		types.NewFunc(0, pkgB, "Read", types.NewSignatureType(
			nil, nil, nil,
			types.NewTuple(types.NewParam(0, nil, "n", types.Typ[types.Int])),
			nil, false,
		)),
	}, nil)
	readNoArg.Complete()
	readIntArg.Complete()
	assert.False(t, linknameTypesMatch(readNoArg, readIntArg, sizes))

	unionIface := types.NewInterfaceType(nil, []types.Type{
		types.NewUnion([]*types.Term{types.NewTerm(true, types.Typ[types.Int])}),
	})
	unionIface.Complete()
	anyIface := types.Universe.Lookup("any").Type()
	compIface := types.Universe.Lookup("comparable").Type()
	assert.False(t, linknameTypesMatch(compIface, anyIface, sizes))
	assert.False(t, linknameTypesMatch(anyIface, readNoArg, sizes))
	assert.False(t, linknameTypesMatch(unionIface, anyIface, sizes))
	assert.False(t, linknameTypesMatch(anyIface, unionIface, sizes))

	tp := types.NewTypeParam(types.NewTypeName(0, pkgA, "T", nil), anyIface)
	assert.False(t, linknameTypesMatch(tp, types.Typ[types.Int], sizes))

	genericSig := types.NewSignatureType(
		nil, nil,
		[]*types.TypeParam{tp},
		nil, nil, false,
	)
	plainSig := types.NewSignatureType(nil, nil, nil, nil, nil, false)
	assert.False(t, linknameTypesMatch(genericSig, plainSig, sizes))
}

func TestLinknameTypesMatch_AtomicInt64LayoutMismatchOn386(t *testing.T) {
	t.Parallel()

	src := `package layouttest

import "sync/atomic"

type targetState struct {
	b byte
	v atomic.Int64
}

type localAtomicMirror struct {
	_ struct{}
	_ struct{}
	v int64
}

type bridgeState struct {
	b byte
	v localAtomicMirror
}
`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "layout.go", src, 0)
	require.NoError(t, err)

	cfg := types.Config{Importer: importer.Default()}
	pkg, err := cfg.Check("example.com/layouttest", fset, []*goast.File{file}, nil)
	require.NoError(t, err)

	bridgeType := pkg.Scope().Lookup("bridgeState").Type()
	targetType := pkg.Scope().Lookup("targetState").Type()

	// On 64-bit targets int64 already has 8-byte alignment, so both layouts match.
	assert.True(t, linknameTypesMatch(bridgeType, targetType, types.SizesFor("gc", "amd64")))

	// On 32-bit targets sync/atomic.Int64 carries sync/atomic.align64 (align=8, offset=8
	// after byte), whereas the local struct only gets 4-byte alignment (offset=4).
	assert.False(t, linknameTypesMatch(bridgeType, targetType, types.SizesFor("gc", "386")))

	// Even when compared directly without a leading byte field, alignment diverges on 32-bit.
	assert.False(t, linknameTypesMatch(
		pkg.Scope().Lookup("localAtomicMirror").Type(),
		pkg.Scope().Lookup("targetState").Type().Underlying().(*types.Struct).Field(1).Type(),
		types.SizesFor("gc", "386"),
	))
}
