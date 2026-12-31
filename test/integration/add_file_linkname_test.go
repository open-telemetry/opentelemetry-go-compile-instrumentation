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
		{
			name:   "marked runtime GLS symbol compiles and executes cleanly",
			target: "main",
			bridgeSource: `//go:build ignore

package ignored

import _ "unsafe"

//go:linkname hooksSuppressed runtime.HooksSuppressed
func hooksSuppressed() bool

func init() {
	println("suppressed:", hooksSuppressed())
}
`,
			wantOut: "suppressed: false\nsvc\nmain",
		},
		{
			name:   "unmarked runtime GLS symbol fails in setup",
			target: "main",
			bridgeSource: `//go:build ignore

package ignored

import _ "unsafe"

//go:linkname getTraceCtx runtime.GetTraceContextFromGLS
func getTraceCtx() any

func init() {
	println(getTraceCtx() == nil)
}
`,
			wantErr: `target symbol "GetTraceContextFromGLS" not found`,
		},
		{
			name:   "cross-package unsafe.Pointer and structural struct bridges compile and run",
			target: "main",
			bridgeSource: `//go:build ignore

package ignored

import (
	"unsafe"
	_ "example.com/linkapp/hooks"
)

type localSecretCfg struct {
	label string
}

//go:linkname secretPtrBridge example.com/linkapp/hooks.SecretPtr
var secretPtrBridge unsafe.Pointer

//go:linkname readSecretPtrBridge example.com/linkapp/hooks.ReadSecretPtr
func readSecretPtrBridge(p unsafe.Pointer) string

//go:linkname readSecretCfgBridge example.com/linkapp/hooks.ReadSecretCfg
func readSecretCfgBridge(cfg localSecretCfg) string

func init() {
	println(readSecretPtrBridge(secretPtrBridge), readSecretCfgBridge(localSecretCfg{label: "val-ok"}))
}
`,
			wantOut: "ptr-ok val-ok\nsvc\nmain",
		},
		{
			name:   "wrong typed pointer to unexported struct fails in setup",
			target: "main",
			bridgeSource: `//go:build ignore

package ignored

import (
	_ "example.com/linkapp/hooks"
	_ "unsafe"
)

type wrongCfg struct {
	count int
}

//go:linkname readSecretPtrBridge example.com/linkapp/hooks.ReadSecretPtr
func readSecretPtrBridge(p *wrongCfg) string

func init() {
	println(readSecretPtrBridge(&wrongCfg{count: 1}))
}
`,
			wantErr: "signature mismatch",
		},
		{
			name:   "uintptr for pointer parameter fails in setup",
			target: "main",
			bridgeSource: `//go:build ignore

package ignored

import (
	_ "example.com/linkapp/hooks"
	_ "unsafe"
)

//go:linkname readSecretPtrBridge example.com/linkapp/hooks.ReadSecretPtr
func readSecretPtrBridge(p uintptr) string

func init() {
	println(readSecretPtrBridge(0))
}
`,
			wantErr: "signature mismatch",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			appDir := t.TempDir()
			writeTestFile(t, appDir, "go.mod", "module example.com/linkapp\n\ngo 1.25.0\n")
			writeTestFile(t, appDir, "hooks/hooks.go", `package hooks

type secretCfg struct {
	label string
}

var Offset = 7
var SecretPtr = &secretCfg{label: "ptr-ok"}

func ReadSecretPtr(cfg *secretCfg) string {
	return cfg.label
}

func ReadSecretCfg(cfg secretCfg) string {
	return cfg.label
}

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

func TestAddFileLinksAcrossTestCycle(t *testing.T) {
	t.Parallel()
	otelc, err := testutil.OtelcPath()
	require.NoError(t, err)
	dir := t.TempDir()
	writeTestFile(t, dir, "go.mod", "module example.com/app\n\ngo 1.26.0\n")
	writeTestFile(t, dir, "service/service.go", `package service
var Check func() bool
func Answer() int { return 42 }
`)
	writeTestFile(t, dir, "service/service_test.go", `package service
import "testing"
func TestReady(t *testing.T) {
	if Check == nil || !Check() {
		t.Fatal("missing bridge or uninitialized hook")
	}
	t.Log("hook ready")
}
`)
	writeTestFile(t, dir, "hooks/hooks.go", `package hooks
import "example.com/app/service"
var ready bool
func init() { ready = service.Answer() == 42 }
func Ready() bool { return ready }
`)
	writeTestFile(t, dir, "rules/doc.go", `package rules
func init() { println("source package initialized") }
`)
	writeTestFile(t, dir, "rules/bridge.go", `//go:build ignore

package rules
import _ "unsafe"

//go:linkname hookReady example.com/app/hooks.Ready
func hookReady() bool

func init() { Check = hookReady }
`)
	writeTestFile(t, dir, "rules.yml", `instrument_service:
  target: example.com/app/service
  do:
    - add_file:
        file: bridge.go
        path: example.com/app/rules
        links: [example.com/app/hooks]
`)
	env := append(os.Environ(), "GOWORK=off", "OTELC_RULES=rules.yml")
	out := runOtelcCommand(t, dir, env, otelc, "go", "test", "-count=1", "-v", "./...")
	require.Contains(t, out, "hook ready")
	require.NotContains(t, out, "source package initialized")
}
