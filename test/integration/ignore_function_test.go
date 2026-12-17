// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package test

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestIgnoreFunctionSkipsEveryRule builds an application with a function that
// has //otelc:ignore above it. No rule changes that function. A hook on a
// function that it calls does not run while it runs: for a direct call, for a
// call in a literal that it calls, in its deferred calls, and when it panics.
// The hook runs on a goroutine that it starts, in a closure that runs after it
// returns, and after it returns. The same rules still apply to another
// function. The hook also does not run for a call in an ignored function of a
// package that no rule targets.
func TestIgnoreFunctionSkipsEveryRule(t *testing.T) {
	t.Parallel()

	const module = "example.com/otelc-ignore-function"
	moduleDir := writeRulesModule(t, module)
	writeTestFile(t, moduleDir, "otel.instrumentation.go", fmt.Sprintf(`// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

//go:build tools

package main

import _ "%s/rules"
`, module))
	writeTestFile(t, moduleDir, "main.go", fmt.Sprintf(`// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"strconv"
	"sync"

	"%[1]s/lib"
	"%[1]s/worker"
)

//otelc:ignore
//otelc:span
func ignored(wg *sync.WaitGroup) func() int {
	defer func() { fmt.Println("ignored deferred:", lib.Answer()) }()
	fmt.Println("ignored itoa:", strconv.Itoa(1))
	fmt.Println("ignored answer:", lib.Answer())
	func() { fmt.Println("ignored literal:", lib.Answer()) }()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fmt.Println("go literal:", lib.Answer())
	}()
	<-done
	wg.Add(1)
	go named(wg)
	wg.Wait()
	return func() int { return lib.Answer() }
}

func named(wg *sync.WaitGroup) {
	defer wg.Done()
	fmt.Println("go named:", lib.Answer())
}

//otelc:ignore
func recovers() (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("recovered %%v", r)
		}
	}()
	panic(lib.Answer())
}

//otelc:ignore
func panics() {
	panic(lib.Answer())
}

//otelc:span
func kept() {
	fmt.Println("kept itoa:", strconv.Itoa(2))
	fmt.Println("kept answer:", lib.Answer())
}

func main() {
	var wg sync.WaitGroup
	escaped := ignored(&wg)
	fmt.Println("escaped:", escaped())
	fmt.Println("recovers:", recovers())
	func() {
		defer func() { fmt.Println("recovered outside:", recover()) }()
		panics()
	}()
	fmt.Println("after:", lib.Answer())
	kept()
	fmt.Println("worker answer:", worker.Run())
}
`, module))
	writeTestFile(
		t,
		moduleDir,
		filepath.Join("worker", "worker.go"),
		fmt.Sprintf(`// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package worker

import "%s/lib"

//otelc:ignore
func Run() int {
	return lib.Answer()
}
`, module),
	)
	writeTestFile(t, moduleDir, filepath.Join("rules", "hooks.go"), `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package rules

import (
	"fmt"

	"go.opentelemetry.io/otelc/pkg/hook"
)

func BeforeAnswer(ctx hook.HookContext) {
	_ = ctx
	fmt.Println("hook ran")
}
`)
	writeTestFile(t, moduleDir, filepath.Join("rules", "otelc.yaml"), fmt.Sprintf(`hook_answer:
  target: %[1]s/lib
  where:
    func: Answer
  do:
    - inject_hooks:
        before: BeforeAnswer
        path: %[1]s/rules
code_ignored:
  target: main
  where:
    func: ignored
  do:
    - inject_code:
        imports:
          fmt: fmt
        raw: fmt.Println("inject_code ran in ignored")
code_kept:
  target: main
  where:
    func: kept
  do:
    - inject_code:
        imports:
          fmt: fmt
        raw: fmt.Println("inject_code ran in kept")
span_directive:
  target: main
  where:
    directive: otelc:span
  do:
    - expand_directive:
        imports:
          fmt: fmt
        template: fmt.Println("expand_directive ran in {{ .FuncName }}")
wrap_itoa:
  target: main
  where:
    function_call: strconv.Itoa
  do:
    - wrap_call:
        replace: '"wrapped(" + {{ . }} + ")"'
`, module))

	output := buildAndRun(t, moduleDir)
	assert.Equal(t, "ignored itoa: 1\n"+
		"ignored answer: 42\n"+
		"ignored literal: 42\n"+
		"hook ran\n"+
		"go literal: 42\n"+
		"hook ran\n"+
		"go named: 42\n"+
		"ignored deferred: 42\n"+
		"hook ran\n"+
		"escaped: 42\n"+
		"recovers: recovered 42\n"+
		"recovered outside: 42\n"+
		"hook ran\n"+
		"after: 42\n"+
		"expand_directive ran in kept\n"+
		"inject_code ran in kept\n"+
		"kept itoa: wrapped(2)\n"+
		"hook ran\n"+
		"kept answer: 42\n"+
		"worker answer: 42\n", output)
}
