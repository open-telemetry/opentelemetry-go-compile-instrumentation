// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package hook

// !!! pkg/hook/context.go will auto-sync to tool/internal/instrument/api.tmpl
type HookContext interface {
	// Set the skip call flag, can be used to skip the original function call
	SetSkipCall(bool)
	// Get the skip call flag, can be used to skip the original function call
	IsSkipCall() bool
	// Set the data field, can be used to pass information between Before and After hooks.
	// SetData and SetKeyData are mutually exclusive views of the same underlying field: calling
	// SetData replaces whatever SetKeyData had stored, and calling SetKeyData after SetData(val)
	// discards val and starts a fresh key-value map. The last writer wins.
	SetData(interface{})
	// Get the data field, can be used to pass information between Before and After hooks
	GetData() interface{}
	// Get a value from the data field by key
	GetKeyData(key string) interface{}
	// Set a key-value pair in the data field. See SetData for how this interacts with it.
	SetKeyData(key string, val interface{})
	// Check if a key exists in the data field
	HasKeyData(key string) bool
	// Number of original function parameters
	GetParamCount() int
	// Get the original function parameter at index idx
	GetParam(idx int) interface{}
	// Change the original function parameter at index idx. Passing a nil val
	// stores nil for an interface-typed parameter, and resets a non-nilable
	// parameter (e.g. int or a struct) to its zero value.
	SetParam(idx int, val interface{})
	// Number of original function return values. In a Before hook this is 0
	// unless the hook can replace the call, see SetReturnVal.
	GetReturnValCount() int
	// Get the original function return value at index idx. Return values are
	// only captured after the target function runs, so this is only meaningful
	// in an After hook, or in a Before hook to read back what SetReturnVal
	// stored. On a generic target, each slot whose type is a type parameter
	// panics.
	GetReturnVal(idx int) interface{}
	// Change the original function return value at index idx. In a Before hook
	// this is only meaningful together with SetSkipCall(true): the value is
	// then returned in place of the skipped call's. Call both in the hook
	// itself, or in a function it passes the HookContext to. Calling it from
	// a Before hook without SetSkipCall(true) is unsupported. On a generic
	// target, each slot whose type is a type parameter panics. Passing a nil
	// val stores nil for an interface-typed return value, and resets a
	// non-nilable return value (e.g. int or a struct) to its zero value.
	SetReturnVal(idx int, val interface{})
	// Get the original function name
	GetFuncName() string
	// Get the package name of the original function
	GetPackageName() string
}
