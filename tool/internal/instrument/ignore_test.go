// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package instrument

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFuncIgnored(t *testing.T) {
	root := parseFile(t, `package main

//otelc:ignore
func ignored() {}

func kept() {}
`)

	assert.True(t, funcIgnored(findFuncDeclInFile(t, root, "ignored")))
	assert.False(t, funcIgnored(findFuncDeclInFile(t, root, "kept")))
	assert.False(t, funcIgnored(nil), "code outside a function is never ignored")
}

// TestApplyIgnoredFuncs_LinknameCollisionPropagatesError covers the
// otelc_SuppressHooks collision branch as applyIgnoredFuncs's caller
// actually observes it: it must fail instead of silently instrumenting with
// a call to whatever the colliding function does.
func TestApplyIgnoredFuncs_LinknameCollisionPropagatesError(t *testing.T) {
	root := parseFile(t, `package main

func otelc_SuppressHooks() {}

//otelc:ignore
func ignored() {
	println("direct")
}
`)

	_, err := newTestPhase().applyIgnoredFuncs(root)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "otelc_SuppressHooks")
}

// TestApplyIgnoredFuncs_UnsuppressLinknameCollisionPropagatesError covers the
// otelc_UnsuppressHooks collision branch specifically: it is only checked
// once the otelc_SuppressHooks declaration above it has already succeeded.
func TestApplyIgnoredFuncs_UnsuppressLinknameCollisionPropagatesError(t *testing.T) {
	root := parseFile(t, `package main

func otelc_UnsuppressHooks() {}

//otelc:ignore
func ignored() {
	println("direct")
}
`)

	_, err := newTestPhase().applyIgnoredFuncs(root)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "otelc_UnsuppressHooks")
}

func TestApplyIgnoredFuncs_SuppressesHooksInFunctionBody(t *testing.T) {
	root := parseFile(t, `package main

import "fmt"

//otelc:ignore
func ignored() (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%v", r)
		}
	}()
	go func() {
		fmt.Println("goroutine")
	}()
	fmt.Println("direct")
	return nil
}

func kept() {
	fmt.Println("kept")
}
`)

	changed, err := newTestPhase().applyIgnoredFuncs(root)
	require.NoError(t, err)
	assert.True(t, changed)

	src := renderFile(t, root)
	assert.Contains(t, src, `func ignored() (err error) {
	otelc_SuppressHooks()
	defer otelc_UnsuppressHooks()
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%v", r)
		}
	}()
	go func() {
		fmt.Println("goroutine")
	}()
	fmt.Println("direct")
`)
	assert.Contains(t, src, "func kept() {\n\tfmt.Println(\"kept\")\n}")
	assert.Equal(t, 1, strings.Count(src, "\totelc_SuppressHooks()"),
		"only the body of the ignored function turns off hooks, not its literals")
	assert.NotContains(t, src, `"runtime"`)
	assert.Contains(t, src, `_ "unsafe"`)
	assert.Contains(t, src, "//go:linkname otelc_SuppressHooks runtime.SuppressHooks")
	assert.Contains(t, src, "//go:linkname otelc_UnsuppressHooks runtime.UnsuppressHooks")
}

func TestApplyIgnoredFuncs_LeavesFunctionsWithoutCallsAlone(t *testing.T) {
	const source = `package main

//otelc:ignore
func leaf(a, b int) int {
	return a + b
}

//otelc:ignore
func Asm(x int) int

//otelc:ignore
func returnsLiteral() func() {
	return func() {
		println("later")
	}
}
`
	root := parseFile(t, source)

	changed, err := newTestPhase().applyIgnoredFuncs(root)
	require.NoError(t, err)
	assert.False(t, changed)
	assert.Equal(t, renderFile(t, parseFile(t, source)), renderFile(t, root))
}

func TestApplyIgnoredFuncs_CallOfALiteralCounts(t *testing.T) {
	root := parseFile(t, `package main

//otelc:ignore
func callsLiteral() {
	func() {
		println("now")
	}()
}
`)

	changed, err := newTestPhase().applyIgnoredFuncs(root)
	require.NoError(t, err)
	assert.True(t, changed)
	assert.Contains(t, renderFile(t, root), `func callsLiteral() {
	otelc_SuppressHooks()
	defer otelc_UnsuppressHooks()
	func() {
		println("now")
	}()
}`)
}

func TestApplyIgnoredFuncs_SkipsPackageRuntime(t *testing.T) {
	root := parseFile(t, `package runtime

//otelc:ignore
func Run() {
	hooked()
}

func hooked() {}
`)

	ip := newTestPhase()
	ip.compileArgs = []string{"-p", "runtime"}
	changed, err := ip.applyIgnoredFuncs(root)
	require.NoError(t, err)
	assert.False(t, changed)
	assert.NotContains(t, renderFile(t, root), "SuppressHooks")
}

func TestApplyIgnoredFuncs_DeduplicatesLinknameDecls(t *testing.T) {
	ip := newTestPhase()
	ip.compileArgs = []string{"-p", "example.com/app"}

	// One file uses both forms of //otelc:ignore, in the order instrumentFile
	// applies them.
	file1 := parseFile(t, `package app

//otelc:ignore
func First() {
	helper()
}

func Other() {
	//otelc:ignore
	helper()
}

func helper() {}
`)
	changed, err := ip.applyIgnoredCallSites(file1)
	require.NoError(t, err)
	require.True(t, changed)
	changed, err = ip.applyIgnoredFuncs(file1)
	require.NoError(t, err)
	require.True(t, changed)
	src1 := renderFile(t, file1)
	assert.Equal(t, 1, strings.Count(src1, "func otelc_SuppressHooks()"))
	assert.Equal(t, 1, strings.Count(src1, "func otelc_UnsuppressHooks()"))
	assert.Equal(t, 1, strings.Count(src1, `_ "unsafe"`))

	file2 := parseFile(t, `package app

//otelc:ignore
func Second() {
	helper()
}
`)
	changed, err = ip.applyIgnoredFuncs(file2)
	require.NoError(t, err)
	require.True(t, changed)
	src2 := renderFile(t, file2)
	assert.Contains(t, src2, "\totelc_SuppressHooks()")
	assert.NotContains(t, src2, "func otelc_SuppressHooks()", "the package already declares the stub")
	assert.NotContains(t, src2, `"unsafe"`)
}
