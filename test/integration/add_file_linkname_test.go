//go:build integration

// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/test/testutil"
	"go.opentelemetry.io/otelc/tool/util"
)

// TestAddFileLinknameValidation checks that otelc setup validates bodyless
// //go:linkname declarations in active add_file sources against their target
// symbols and rejects signature or //go:noescape mismatches before linking.
func TestAddFileLinknameValidation(t *testing.T) {
	t.Parallel()

	otelcPath, err := testutil.OtelcPath()
	require.NoError(t, err)
	otelcPath, err = filepath.Abs(otelcPath)
	require.NoError(t, err)

	tests := []struct {
		name         string
		target       string
		bridgeSource string
		wantErr      string
		wantOut      string
	}{
		{
			name:   "aligned main bridge compiles and executes cleanly",
			target: "main",
			bridgeSource: `//go:build ignore

package ignored

import (
	_ "example.com/linkapp/hooks"
	_ "unsafe"
)

//go:linkname greetBridge example.com/linkapp/hooks.Greet
func greetBridge(name string) string

//go:linkname offsetBridge example.com/linkapp/hooks.Offset
var offsetBridge int

//go:linkname mainGreeting main.localSecret
func mainGreeting(cfg mainCfg) string

func init() {
	println(greetBridge("otelc"), offsetBridge, mainGreeting(mainCfg{label: "ok"}))
}
`,
			wantOut: "hello otelc 7 ok\nsvc\nmain",
		},
		{
			name:   "aligned library package bridge compiles cleanly",
			target: "example.com/linkapp/svc",
			bridgeSource: `//go:build ignore

package ignored

import (
	_ "example.com/linkapp/hooks"
	_ "unsafe"
)

//go:linkname greetBridge example.com/linkapp/hooks.Greet
func greetBridge(name string) string

func init() {
	println(greetBridge("svc"))
}
`,
			wantOut: "hello svc\nsvc\nmain",
		},
		{
			name:   "drifting parameter signature fails in setup",
			target: "main",
			bridgeSource: `//go:build ignore

package ignored

import (
	_ "example.com/linkapp/hooks"
	_ "unsafe"
)

//go:linkname greetBridge example.com/linkapp/hooks.Greet
func greetBridge(count int) string

func init() {
	println(greetBridge(1))
}
`,
			wantErr: "signature mismatch",
		},
		{
			name:   "go:noescape on Go-bodied target fails in setup",
			target: "main",
			bridgeSource: `//go:build ignore

package ignored

import (
	_ "example.com/linkapp/hooks"
	_ "unsafe"
)

//go:linkname greetPtrBridge example.com/linkapp/hooks.GreetPtr
//go:noescape
func greetPtrBridge(p *int)

func init() {
	v := 1
	greetPtrBridge(&v)
}
`,
			wantErr: "which has a body",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			appDir := t.TempDir()
			writeTestFile(t, appDir, "go.mod", "module example.com/linkapp\n\ngo 1.25.0\n")
			writeTestFile(t, appDir, "hooks/hooks.go", `package hooks

var Offset = 7

func Greet(name string) string {
	return "hello " + name
}

func GreetPtr(p *int) {
	*p++
}
`)
			writeTestFile(t, appDir, "svc/svc.go", `package svc

func Hello() {
	println("svc")
}
`)
			writeTestFile(t, appDir, "rules/doc.go", "package rules\n")
			writeTestFile(t, appDir, "rules/bridge.go", tt.bridgeSource)
			writeTestFile(t, appDir, "main.go", `package main

import "example.com/linkapp/svc"

type mainCfg struct {
	label string
}

func localSecret(cfg mainCfg) string {
	return cfg.label
}

func main() {
	svc.Hello()
	println("main")
}
`)
			writeTestFile(t, appDir, "rules.yml", `linkname_bridge:
  target: `+tt.target+`
  do:
    - add_file:
        file: bridge.go
        path: example.com/linkapp/rules
`)

			bin := filepath.Join(appDir, "app")
			if util.IsWindows() {
				bin += ".exe"
			}
			cmd := exec.CommandContext(t.Context(), otelcPath, "go", "build", "-o", bin, ".")
			cmd.Dir = appDir
			cmd.Env = append(os.Environ(), "GOWORK=off", "OTELC_RULES=rules.yml")
			out, buildErr := cmd.CombinedOutput()

			if tt.wantErr != "" {
				require.Error(t, buildErr, "build must fail during setup:\n%s", out)
				assert.Contains(t, string(out), tt.wantErr)
				return
			}
			require.NoError(t, buildErr, "build must succeed:\n%s", out)

			runOut, runErr := exec.CommandContext(t.Context(), bin).CombinedOutput()
			require.NoError(t, runErr, string(runOut))
			assert.Equal(t, tt.wantOut, strings.TrimSpace(string(runOut)))
		})
	}
}
