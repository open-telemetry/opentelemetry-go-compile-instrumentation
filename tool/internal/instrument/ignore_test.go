// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package instrument

import (
	"context"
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

	modified, err := newTestPhase().applyIgnoredFuncs(context.Background(), root)
	require.NoError(t, err)
	assert.True(t, modified)

	src := renderFile(t, root)
	assert.Contains(t, src, `"runtime"`)
	assert.Contains(t, src, `func ignored() (err error) {
	runtime.SuppressHooks()
	defer runtime.UnsuppressHooks()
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
	assert.Equal(t, 1, strings.Count(src, "runtime.SuppressHooks()"),
		"only the body of the ignored function turns off hooks, not its literals")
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

	modified, err := newTestPhase().applyIgnoredFuncs(context.Background(), root)
	require.NoError(t, err)
	assert.False(t, modified)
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

	modified, err := newTestPhase().applyIgnoredFuncs(context.Background(), root)
	require.NoError(t, err)
	assert.True(t, modified)
	assert.Contains(t, renderFile(t, root), `func callsLiteral() {
	runtime.SuppressHooks()
	defer runtime.UnsuppressHooks()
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
	modified, err := ip.applyIgnoredFuncs(context.Background(), root)
	require.NoError(t, err)
	assert.False(t, modified)
	assert.NotContains(t, renderFile(t, root), "SuppressHooks")
}

func TestApplyIgnoredFuncs_RuntimeAlias(t *testing.T) {
	tests := []struct {
		name      string
		source    string
		qualifier string
		imported  string
	}{
		{
			name: "file alias for runtime is reused",
			source: `package main

import rt "runtime"

//otelc:ignore
func Run() {
	rt.GC()
}
`,
			qualifier: "rt",
			imported:  `rt "runtime"`,
		},
		{
			name: "another package named runtime",
			source: `package main

import runtime "example.com/app/runtime"

//otelc:ignore
func Run() {
	runtime.Start()
}
`,
			qualifier: "otelcRuntime",
			imported:  `otelcRuntime "runtime"`,
		},
		{
			name: "parameter named runtime",
			source: `package main

//otelc:ignore
func Run(runtime string) {
	println(runtime)
}
`,
			qualifier: "otelcRuntime",
			imported:  `otelcRuntime "runtime"`,
		},
		{
			name: "local named runtime in the body",
			source: `package main

//otelc:ignore
func Run() {
	runtime := "local"
	println(runtime)
}
`,
			qualifier: "runtime",
			imported:  `"runtime"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := parseFile(t, tt.source)

			modified, err := newTestPhase().applyIgnoredFuncs(context.Background(), root)
			require.NoError(t, err)
			assert.True(t, modified)

			src := renderFile(t, root)
			assert.Contains(t, src, tt.imported)
			assert.Contains(t, src, "\t"+tt.qualifier+".SuppressHooks()\n\tdefer "+tt.qualifier+".UnsuppressHooks()\n")
		})
	}
}

func TestApplyIgnoredFuncs_BothRuntimeNamesTaken(t *testing.T) {
	root := parseFile(t, `package main

//otelc:ignore
func Run(runtime, otelcRuntime string) {
	println(runtime, otelcRuntime)
}
`)

	modified, err := newTestPhase().applyIgnoredFuncs(context.Background(), root)
	require.Error(t, err)
	assert.False(t, modified)
	assert.Contains(t, err.Error(), "rename one of them")
}
