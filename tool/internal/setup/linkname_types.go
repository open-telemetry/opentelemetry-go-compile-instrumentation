// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package setup

import (
	gobuild "go/build"
	"go/types"
	"slices"

	"golang.org/x/tools/go/packages"
)

type linknameTypePair struct {
	bridge types.Type
	target types.Type
}

func linknameTypesSizes(pkg *packages.Package) types.Sizes {
	if pkg != nil && pkg.TypesSizes != nil {
		return pkg.TypesSizes
	}
	return types.SizesFor("gc", gobuild.Default.GOARCH)
}

// linknameTypesMatch checks ABI compatibility between a rule's bridge
// declaration type and the target symbol's type across package boundaries.
// Unlike strict types.Identical, it unwraps defined/named types to their
// underlying structural layout, verifies struct Sizeof/Alignof/Offsetsof
// against target sizes, and permits a local unsafe.Pointer to match any
// target pointer while still verifying pointed-to element types whenever the
// bridge keeps a typed pointer.
func linknameTypesMatch(bridge, target types.Type, sizes types.Sizes) bool {
	if bridge == nil || target == nil {
		return false
	}
	return matchLinknameTypes(bridge, target, make(map[linknameTypePair]bool), sizes)
}

func matchLinknameTypes(bridge, target types.Type, seen map[linknameTypePair]bool, sizes types.Sizes) bool {
	bridge = types.Unalias(bridge)
	target = types.Unalias(target)

	if types.Identical(bridge, target) {
		return true
	}

	pair := linknameTypePair{bridge: bridge, target: target}
	if seen[pair] {
		return true
	}
	seen[pair] = true

	bridge = unwrapLinknameNamed(bridge)
	target = unwrapLinknameNamed(target)

	if isUnsafePointerType(bridge) {
		return isUnsafePointerType(target) || isPointerType(target)
	}
	if isUnsafePointerType(target) {
		return false
	}

	return matchUnwrappedLinknameTypes(bridge, target, seen, sizes)
}

func matchUnwrappedLinknameTypes(
	bridge, target types.Type,
	seen map[linknameTypePair]bool,
	sizes types.Sizes,
) bool {
	switch b := bridge.(type) {
	case *types.Basic:
		t, ok := target.(*types.Basic)
		return ok && b.Kind() == t.Kind()
	case *types.Pointer:
		t, ok := target.(*types.Pointer)
		return ok && matchLinknameTypes(b.Elem(), t.Elem(), seen, sizes)
	case *types.Slice:
		t, ok := target.(*types.Slice)
		return ok && matchLinknameTypes(b.Elem(), t.Elem(), seen, sizes)
	case *types.Array:
		t, ok := target.(*types.Array)
		return ok && b.Len() == t.Len() && matchLinknameTypes(b.Elem(), t.Elem(), seen, sizes)
	case *types.Map:
		t, ok := target.(*types.Map)
		return ok && matchLinknameTypes(b.Key(), t.Key(), seen, sizes) &&
			matchLinknameTypes(b.Elem(), t.Elem(), seen, sizes)
	case *types.Chan:
		t, ok := target.(*types.Chan)
		return ok && b.Dir() == t.Dir() && matchLinknameTypes(b.Elem(), t.Elem(), seen, sizes)
	case *types.Signature:
		t, ok := target.(*types.Signature)
		return ok && matchLinknameSignatures(b, t, seen, sizes)
	case *types.Struct:
		t, ok := target.(*types.Struct)
		return ok && matchLinknameStructs(b, t, seen, sizes)
	case *types.Interface:
		t, ok := target.(*types.Interface)
		return ok && matchLinknameInterfaces(b, t, seen, sizes)
	default:
		return false
	}
}

func unwrapLinknameNamed(t types.Type) types.Type {
	for {
		t = types.Unalias(t)
		named, ok := t.(*types.Named)
		if !ok {
			return t
		}
		t = named.Underlying()
	}
}

func isUnsafePointerType(t types.Type) bool {
	basic, ok := t.(*types.Basic)
	return ok && basic.Kind() == types.UnsafePointer
}

func isPointerType(t types.Type) bool {
	_, ok := t.(*types.Pointer)
	return ok
}

func matchLinknameTuples(bridge, target *types.Tuple, seen map[linknameTypePair]bool, sizes types.Sizes) bool {
	if bridge.Len() != target.Len() {
		return false
	}
	for i := range bridge.Len() {
		if !matchLinknameTypes(bridge.At(i).Type(), target.At(i).Type(), seen, sizes) {
			return false
		}
	}
	return true
}

func matchLinknameSignatures(
	bridge, target *types.Signature,
	seen map[linknameTypePair]bool,
	sizes types.Sizes,
) bool {
	if bridge.Variadic() != target.Variadic() ||
		(bridge.Recv() != nil) != (target.Recv() != nil) ||
		bridge.TypeParams().Len() != 0 ||
		target.TypeParams().Len() != 0 {
		return false
	}
	return matchLinknameTuples(bridge.Params(), target.Params(), seen, sizes) &&
		matchLinknameTuples(bridge.Results(), target.Results(), seen, sizes)
}

func matchLinknameStructs(
	bridge, target *types.Struct,
	seen map[linknameTypePair]bool,
	sizes types.Sizes,
) bool {
	n := bridge.NumFields()
	if n != target.NumFields() {
		return false
	}
	if !linknameStructLayoutsMatch(bridge, target, sizes) {
		return false
	}
	for i := range n {
		bf := bridge.Field(i)
		tf := target.Field(i)
		if !linknameFieldNamesCompatible(bf, tf) {
			return false
		}
		if !matchLinknameTypes(bf.Type(), tf.Type(), seen, sizes) {
			return false
		}
	}
	return true
}

func linknameStructLayoutsMatch(bridge, target *types.Struct, sizes types.Sizes) bool {
	if sizes == nil {
		return true
	}
	if sizes.Sizeof(bridge) != sizes.Sizeof(target) ||
		sizes.Alignof(bridge) != sizes.Alignof(target) {
		return false
	}
	n := bridge.NumFields()
	if n == 0 {
		return true
	}
	bFields := make([]*types.Var, n)
	tFields := make([]*types.Var, n)
	for i := range n {
		bFields[i] = bridge.Field(i)
		tFields[i] = target.Field(i)
	}
	return slices.Equal(sizes.Offsetsof(bFields), sizes.Offsetsof(tFields))
}

func linknameFieldNamesCompatible(bf, tf *types.Var) bool {
	if bf.Embedded() && tf.Embedded() {
		return true
	}
	return bf.Name() == tf.Name() || bf.Name() == "_" || tf.Name() == "_"
}

func matchLinknameInterfaces(
	bridge, target *types.Interface,
	seen map[linknameTypePair]bool,
	sizes types.Sizes,
) bool {
	if !bridge.IsMethodSet() || !target.IsMethodSet() {
		return false
	}
	if bridge.IsComparable() != target.IsComparable() || bridge.NumMethods() != target.NumMethods() {
		return false
	}
	for i := range bridge.NumMethods() {
		bm := bridge.Method(i)
		tm := target.Method(i)
		if bm.Id() != tm.Id() {
			return false
		}
		if !matchLinknameTypes(bm.Type(), tm.Type(), seen, sizes) {
			return false
		}
	}
	return true
}
