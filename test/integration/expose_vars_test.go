// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

//go:build integration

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

type exposeVarsPaths struct {
	otelcPath  string
	pkgReplace string
}

func exposeVarsTestPaths(t *testing.T) exposeVarsPaths {
	t.Helper()

	otelcPath, err := testutil.OtelcPath()
	require.NoError(t, err)
	otelcPath, err = filepath.Abs(otelcPath)
	require.NoError(t, err)

	repoRoot, rootErr := filepath.Abs("../..")
	require.NoError(t, rootErr)
	return exposeVarsPaths{
		otelcPath:  otelcPath,
		pkgReplace: filepath.Join(repoRoot, "pkg"),
	}
}

func TestExposeVars(t *testing.T) {
	t.Parallel()

	paths := exposeVarsTestPaths(t)
	otelcPath, pkgReplace := paths.otelcPath, paths.pkgReplace

	t.Run("hook reads unexported inferred var and locks unexported mutex", func(t *testing.T) {
		t.Parallel()

		appDir := t.TempDir()
		writeTestFile(t, appDir, "go.mod", "module example.com/expapp\n\ngo 1.25.0\n\n"+
			"require go.opentelemetry.io/otelc/pkg v0.0.0\n\n"+
			"replace go.opentelemetry.io/otelc/pkg => "+pkgReplace+"\n")
		writeTestFile(t, appDir, "svc/svc.go", `package svc

import "sync"

type Client struct {
	Name string
}

var (
	defaultClient = &Client{Name: "default-client"}
	mu            sync.Mutex
	hits          int
)

func Work() {
	mu.Lock()
	hits++
	mu.Unlock()
	println("work", hits)
}
`)
		writeTestFile(t, appDir, "hooks/hooks.go", `package hooks

import (
	"sync"
	_ "unsafe"

	"go.opentelemetry.io/otelc/pkg/hook"

	"example.com/expapp/svc"
)

//go:linkname getDefaultClient example.com/expapp/svc.otelcVar_defaultClient
func getDefaultClient() **svc.Client

//go:linkname getMu example.com/expapp/svc.otelcVar_mu
func getMu() *sync.Mutex

//go:linkname getHits example.com/expapp/svc.otelcVar_hits
func getHits() *int

func BeforeWork(_ hook.HookContext) {
	m := getMu()
	m.Lock()
	h := *getHits()
	m.Unlock()
	c := *getDefaultClient()
	println("hook", c.Name, h)
}
`)
		writeTestFile(t, appDir, "main.go", `package main

import "example.com/expapp/svc"

func main() {
	svc.Work()
	svc.Work()
}
`)
		writeTestFile(t, appDir, "rules.yml", `version: "v1.2.0"

expose_svc_vars:
  target: example.com/expapp/svc
  do:
    - expose_vars:
        names:
          - defaultClient
          - mu
          - hits

hook_svc_work:
  target: example.com/expapp/svc
  where:
    func: Work
  do:
    - inject_hooks:
        before: BeforeWork
        path: example.com/expapp/hooks
`)

		out := buildAndRunExposeVars(t, otelcPath, appDir)
		assert.Equal(t, "hook default-client 0\nwork 1\nhook default-client 1\nwork 2", out)
	})

	t.Run("add_file bridge pulls exposed var and runs cleanly", func(t *testing.T) {
		t.Parallel()

		appDir := t.TempDir()
		writeTestFile(t, appDir, "go.mod", "module example.com/expbridge\n\ngo 1.25.0\n")
		writeTestFile(t, appDir, "svc/svc.go", `package svc

type Client struct {
	Name string
}

var defaultClient = &Client{Name: "bridge-client"}

func Ping() {
	println("ping")
}
`)
		writeTestFile(t, appDir, "rules/doc.go", "package rules\n")
		writeTestFile(t, appDir, "rules/bridge.go", `//go:build ignore

package ignored

import (
	_ "unsafe"

	"example.com/expbridge/svc"
)

//go:linkname getDefaultClient example.com/expbridge/svc.otelcVar_defaultClient
func getDefaultClient() **svc.Client

func init() {
	println("bridge", (*getDefaultClient()).Name)
}
`)
		writeTestFile(t, appDir, "main.go", `package main

import "example.com/expbridge/svc"

func main() {
	svc.Ping()
}
`)
		writeTestFile(t, appDir, "rules.yml", `version: "v1.2.0"

expose_svc:
  target: example.com/expbridge/svc
  do:
    - expose_vars:
        names:
          - defaultClient

bridge_main:
  target: main
  do:
    - add_file:
        file: bridge.go
        path: example.com/expbridge/rules
`)

		out := buildAndRunExposeVars(t, otelcPath, appDir)
		assert.Equal(t, "bridge bridge-client\nping", out)
	})

	t.Run("transitive type not directly imported by target package", func(t *testing.T) {
		t.Parallel()

		appDir := t.TempDir()
		writeTestFile(t, appDir, "go.mod", "module example.com/exptrans\n\ngo 1.25.0\n\n"+
			"require go.opentelemetry.io/otelc/pkg v0.0.0\n\n"+
			"replace go.opentelemetry.io/otelc/pkg => "+pkgReplace+"\n")
		writeTestFile(t, appDir, "pkga/pkga.go", `package pkga

type Token struct {
	Value string
}
`)
		writeTestFile(t, appDir, "pkgb/pkgb.go", `package pkgb

import "example.com/exptrans/pkga"

func NewToken() pkga.Token {
	return pkga.Token{Value: "transitive-ok"}
}
`)
		writeTestFile(t, appDir, "svc/svc.go", `package svc

import "example.com/exptrans/pkgb"

var tok = pkgb.NewToken()

func Run() {
	println("run")
}
`)
		writeTestFile(t, appDir, "hooks/hooks.go", `package hooks

import (
	_ "unsafe"

	"go.opentelemetry.io/otelc/pkg/hook"

	"example.com/exptrans/pkga"
)

//go:linkname getTok example.com/exptrans/svc.otelcVar_tok
func getTok() *pkga.Token

func BeforeRun(_ hook.HookContext) {
	println("tok", getTok().Value)
}
`)
		writeTestFile(t, appDir, "main.go", `package main

import "example.com/exptrans/svc"

func main() {
	svc.Run()
}
`)
		writeTestFile(t, appDir, "rules.yml", `version: "v1.2.0"

expose_tok:
  target: example.com/exptrans/svc
  do:
    - expose_vars:
        names:
          - tok

hook_run:
  target: example.com/exptrans/svc
  where:
    func: Run
  do:
    - inject_hooks:
        before: BeforeRun
        path: example.com/exptrans/hooks
`)

		out := buildAndRunExposeVars(t, otelcPath, appDir)
		assert.Equal(t, "tok transitive-ok\nrun", out)
	})

	t.Run("glob target isolates resolved types across multiple packages", func(t *testing.T) {
		t.Parallel()

		appDir := t.TempDir()
		writeTestFile(t, appDir, "go.mod", "module example.com/expglob\n\ngo 1.25.0\n\n"+
			"require go.opentelemetry.io/otelc/pkg v0.0.0\n\n"+
			"replace go.opentelemetry.io/otelc/pkg => "+pkgReplace+"\n")
		writeTestFile(t, appDir, "svc/alpha/alpha.go", `package alpha

var label = "alpha-str"

func Ping() {}
`)
		writeTestFile(t, appDir, "svc/beta/beta.go", `package beta

var label = 42

func Ping() {}
`)
		writeTestFile(t, appDir, "hooks/hooks.go", `package hooks

import (
	_ "unsafe"

	"go.opentelemetry.io/otelc/pkg/hook"
)

//go:linkname getAlphaLabel example.com/expglob/svc/alpha.otelcVar_label
func getAlphaLabel() *string

//go:linkname getBetaLabel example.com/expglob/svc/beta.otelcVar_label
func getBetaLabel() *int

func BeforePing(_ hook.HookContext) {
	println("glob", *getAlphaLabel(), *getBetaLabel())
}
`)
		writeTestFile(t, appDir, "main.go", `package main

import (
	"example.com/expglob/svc/alpha"
	"example.com/expglob/svc/beta"
)

func main() {
	alpha.Ping()
	beta.Ping()
}
`)
		writeTestFile(t, appDir, "rules.yml", `version: "v1.2.0"

expose_all_svc:
  target: example.com/expglob/svc/*
  do:
    - expose_vars:
        names:
          - label

hook_alpha:
  target: example.com/expglob/svc/alpha
  where:
    func: Ping
  do:
    - inject_hooks:
        before: BeforePing
        path: example.com/expglob/hooks
`)

		out := buildAndRunExposeVars(t, otelcPath, appDir)
		assert.Equal(t, "glob alpha-str 42", out)
	})
}

func TestExposeVarsGoTest(t *testing.T) {
	t.Parallel()

	paths := exposeVarsTestPaths(t)
	otelcPath, pkgReplace := paths.otelcPath, paths.pkgReplace

	appDir := t.TempDir()
	writeTestFile(t, appDir, "go.mod", "module example.com/exptestrun\n\ngo 1.25.0\n\n"+
		"require go.opentelemetry.io/otelc/pkg v0.0.0\n\n"+
		"replace go.opentelemetry.io/otelc/pkg => "+pkgReplace+"\n")
	writeTestFile(t, appDir, "svc/svc.go", `package svc

var secret = "from-test"

var Observed string

func Work() {}
`)
	writeTestFile(t, appDir, "svc/svc_test.go", `package svc

import "testing"

func TestWork(t *testing.T) {
	Work()
	if Observed != "from-test" {
		t.Fatalf("got %q, want %q", Observed, "from-test")
	}
}
`)
	writeTestFile(t, appDir, "hooks/hooks.go", `package hooks

import (
	_ "unsafe"

	"go.opentelemetry.io/otelc/pkg/hook"

	"example.com/exptestrun/svc"
)

//go:linkname getSecret example.com/exptestrun/svc.otelcVar_secret
func getSecret() *string

func BeforeWork(_ hook.HookContext) {
	svc.Observed = *getSecret()
}
`)
	writeTestFile(t, appDir, "rules.yml", `version: "v1.2.0"

expose_svc:
  target: example.com/exptestrun/svc
  do:
    - expose_vars:
        names:
          - secret

hook_work:
  target: example.com/exptestrun/svc
  where:
    func: Work
  do:
    - inject_hooks:
        before: BeforeWork
        path: example.com/exptestrun/hooks
`)

	cmd := exec.CommandContext(t.Context(), otelcPath, "go", "test", "-v", "./svc")
	cmd.Dir = appDir
	cmd.Env = append(preparedBuildBaseEnvironment(), "GOWORK=off", "OTELC_RULES=rules.yml")
	out, testErr := cmd.CombinedOutput()
	require.NoError(t, testErr, "otelc go test must pass:\n%s", out)
	assert.Contains(t, string(out), "PASS: TestWork")
}

func TestExposeVarsMainPackage(t *testing.T) {
	t.Parallel()

	paths := exposeVarsTestPaths(t)
	otelcPath, pkgReplace := paths.otelcPath, paths.pkgReplace

	t.Run("otelc go build ./cmd/a with target main exposes var to hook", func(t *testing.T) {
		t.Parallel()

		appDir := t.TempDir()
		writeTestFile(t, appDir, "go.mod", "module example.com/expmain\n\ngo 1.25.0\n\n"+
			"require go.opentelemetry.io/otelc/pkg v0.0.0\n\n"+
			"replace go.opentelemetry.io/otelc/pkg => "+pkgReplace+"\n")
		writeTestFile(t, appDir, "cmd/a/main.go", `package main

var secret = "from-main-build"

func run() {}

func main() {
	run()
}
`)
		writeTestFile(t, appDir, "hooks/hooks.go", `package hooks

import (
	_ "unsafe"

	"go.opentelemetry.io/otelc/pkg/hook"
)

//go:linkname getSecret main.otelcVar_secret
func getSecret() *string

func BeforeRun(_ hook.HookContext) {
	println("main-build", *getSecret())
}
`)
		writeTestFile(t, appDir, "rules.yml", `version: "v1.2.0"

expose_main:
  target: main
  do:
    - expose_vars:
        names:
          - secret

hook_run:
  target: main
  where:
    func: run
  do:
    - inject_hooks:
        before: BeforeRun
        path: example.com/expmain/hooks
`)

		bin := filepath.Join(appDir, "app")
		if util.IsWindows() {
			bin += ".exe"
		}
		cmd := exec.CommandContext(t.Context(), otelcPath, "go", "build", "-o", bin, "./cmd/a")
		cmd.Dir = appDir
		cmd.Env = append(preparedBuildBaseEnvironment(), "GOWORK=off", "OTELC_RULES=rules.yml")
		buildOut, buildErr := cmd.CombinedOutput()
		require.NoError(t, buildErr, "build must succeed:\n%s", buildOut)

		runOut, runErr := exec.CommandContext(t.Context(), bin).CombinedOutput()
		require.NoError(t, runErr, string(runOut))
		assert.Equal(t, "main-build from-main-build", strings.TrimSpace(string(runOut)))
	})

	t.Run("otelc go test ./cmd/a matches main package import path and skips target main", func(t *testing.T) {
		t.Parallel()

		appDir := t.TempDir()
		writeTestFile(t, appDir, "go.mod", "module example.com/expmaintest\n\ngo 1.25.0\n\n"+
			"require go.opentelemetry.io/otelc/pkg v0.0.0\n\n"+
			"replace go.opentelemetry.io/otelc/pkg => "+pkgReplace+"\n")
		writeTestFile(t, appDir, "cmd/a/main.go", `package main

import "example.com/expmaintest/state"

var secret = "from-main-test"

func run() {}

func main() {
	run()
	_ = state.Observed
}
`)
		writeTestFile(t, appDir, "cmd/a/main_test.go", `package main

import (
	"os"
	"testing"

	"example.com/expmaintest/state"
)

func TestRun(t *testing.T) {
	state.Observed = ""
	run()
	want := os.Getenv("WANT_OBSERVED")
	if state.Observed != want {
		t.Fatalf("got %q, want %q", state.Observed, want)
	}
}
`)
		writeTestFile(t, appDir, "state/state.go", `package state

var Observed string
`)
		writeTestFile(t, appDir, "hooks/hooks.go", `package hooks

import (
	_ "unsafe"

	"go.opentelemetry.io/otelc/pkg/hook"

	"example.com/expmaintest/state"
)

//go:linkname getSecret example.com/expmaintest/cmd/a.otelcVar_secret
func getSecret() *string

func BeforeRun(_ hook.HookContext) {
	state.Observed = *getSecret()
}
`)
		writeTestFile(t, appDir, "rules.yml", `version: "v1.2.0"

expose_main_test:
  target: example.com/expmaintest/cmd/a
  do:
    - expose_vars:
        names:
          - secret

hook_run:
  target: example.com/expmaintest/cmd/a
  where:
    func: run
  do:
    - inject_hooks:
        before: BeforeRun
        path: example.com/expmaintest/hooks
`)
		writeTestFile(t, appDir, "rules_main.yml", `version: "v1.2.0"

expose_main_target:
  target: main
  do:
    - expose_vars:
        names:
          - secret
`)

		cmd := exec.CommandContext(t.Context(), otelcPath, "go", "test", "-v", "./cmd/a")
		cmd.Dir = appDir
		cmd.Env = append(
			preparedBuildBaseEnvironment(),
			"GOWORK=off",
			"OTELC_RULES=rules.yml",
			"WANT_OBSERVED=from-main-test",
		)
		out, testErr := cmd.CombinedOutput()
		require.NoError(t, testErr, "otelc go test ./cmd/a with import path target must pass:\n%s", out)
		assert.Contains(t, string(out), "PASS: TestRun")

		workMainDir := filepath.Join(appDir, "work-main")
		cmdMain := exec.CommandContext(t.Context(), otelcPath, "go", "test", "-v", "./cmd/a")
		cmdMain.Dir = appDir
		cmdMain.Env = append(
			preparedBuildBaseEnvironment(),
			"GOWORK=off",
			"OTELC_RULES=rules_main.yml",
			"OTELC_WORK_DIR="+workMainDir,
			"WANT_OBSERVED=",
		)
		outMain, errMain := cmdMain.CombinedOutput()
		require.NoError(t, errMain, "otelc go test ./cmd/a with target main must pass uninstrumented:\n%s", outMain)
		assert.Contains(t, string(outMain), "PASS: TestRun")

		var generatedVarFiles []string
		if _, statErr := os.Stat(workMainDir); statErr == nil {
			walkErr := filepath.WalkDir(workMainDir, func(path string, d os.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if !d.IsDir() && d.Name() == "otelc.vars.go" {
					generatedVarFiles = append(generatedVarFiles, path)
				}
				return nil
			})
			require.NoError(t, walkErr)
		}
		assert.Empty(t, generatedVarFiles)
	})
}

func TestExposeVarsStdlib(t *testing.T) {
	t.Parallel()

	paths := exposeVarsTestPaths(t)
	otelcPath, pkgReplace := paths.otelcPath, paths.pkgReplace

	appDir := t.TempDir()
	writeTestFile(t, appDir, "go.mod", "module example.com/expstd\n\ngo 1.25.0\n\n"+
		"require go.opentelemetry.io/otelc/pkg v0.0.0\n\n"+
		"replace go.opentelemetry.io/otelc/pkg => "+pkgReplace+"\n")
	writeTestFile(t, appDir, "hooks/hooks.go", `package hooks

import (
	_ "unsafe"

	"go.opentelemetry.io/otelc/pkg/hook"
)

//go:linkname getErrInvalidWrite io.otelcVar_errInvalidWrite
func getErrInvalidWrite() *error

func BeforeRun(_ hook.HookContext) {
	println("stdlib", (*getErrInvalidWrite()).Error())
}
`)
	writeTestFile(t, appDir, "main.go", `package main

import "io"

func run() {
	_, _ = io.Discard.Write([]byte("ok"))
}

func main() {
	run()
}
`)
	writeTestFile(t, appDir, "rules.yml", `version: "v1.2.0"

expose_io:
  target: io
  do:
    - expose_vars:
        names:
          - errInvalidWrite

hook_run:
  target: main
  where:
    func: run
  do:
    - inject_hooks:
        before: BeforeRun
        path: example.com/expstd/hooks
`)

	out := buildAndRunExposeVars(t, otelcPath, appDir)
	assert.Equal(t, "stdlib invalid write result", out)
}

func TestExposeVarsForeignAlias(t *testing.T) {
	t.Parallel()

	paths := exposeVarsTestPaths(t)
	otelcPath, pkgReplace := paths.otelcPath, paths.pkgReplace

	appDir := t.TempDir()
	writeTestFile(t, appDir, "go.mod", "module example.com/expalias\n\ngo 1.25.0\n\n"+
		"require go.opentelemetry.io/otelc/pkg v0.0.0\n\n"+
		"replace go.opentelemetry.io/otelc/pkg => "+pkgReplace+"\n")
	writeTestFile(t, appDir, "other/other.go", `package other

import "sync/atomic"

type aliasInt = int

func MakePtr() atomic.Pointer[aliasInt] {
	var p atomic.Pointer[aliasInt]
	v := 99
	p.Store(&v)
	return p
}

func MakeStruct() struct{ X aliasInt } {
	return struct{ X aliasInt }{X: 7}
}
`)
	writeTestFile(t, appDir, "svc/svc.go", `package svc

import "example.com/expalias/other"

var (
	ap = other.MakePtr()
	st = other.MakeStruct()
)

func Run() {}
`)
	writeTestFile(t, appDir, "hooks/hooks.go", `package hooks

import (
	"sync/atomic"
	_ "unsafe"

	"go.opentelemetry.io/otelc/pkg/hook"
)

//go:linkname getAP example.com/expalias/svc.otelcVar_ap
func getAP() *atomic.Pointer[int]

//go:linkname getST example.com/expalias/svc.otelcVar_st
func getST() *struct{ X int }

func BeforeRun(_ hook.HookContext) {
	println("alias", *getAP().Load(), getST().X)
}
`)
	writeTestFile(t, appDir, "main.go", `package main

import "example.com/expalias/svc"

func main() {
	svc.Run()
}
`)
	writeTestFile(t, appDir, "rules.yml", `version: "v1.2.0"

expose_alias_vars:
  target: example.com/expalias/svc
  do:
    - expose_vars:
        names:
          - ap
          - st

hook_run:
  target: example.com/expalias/svc
  where:
    func: Run
  do:
    - inject_hooks:
        before: BeforeRun
        path: example.com/expalias/hooks
`)

	out := buildAndRunExposeVars(t, otelcPath, appDir)
	assert.Equal(t, "alias 99 7", out)
}

func TestExposeVarsDeadCodeStub(t *testing.T) {
	t.Parallel()

	paths := exposeVarsTestPaths(t)
	otelcPath, pkgReplace := paths.otelcPath, paths.pkgReplace

	appDir := t.TempDir()
	writeTestFile(t, appDir, "go.mod", "module example.com/expwarn\n\ngo 1.25.0\n\n"+
		"require go.opentelemetry.io/otelc/pkg v0.0.0\n\n"+
		"replace go.opentelemetry.io/otelc/pkg => "+pkgReplace+"\n")
	writeTestFile(t, appDir, "svc/svc.go", `package svc

import "sync"

var mu sync.Mutex

func Work() {
	println("work")
}
`)
	writeTestFile(t, appDir, "hooks/hooks.go", `package hooks

import (
	"sync"
	_ "unsafe"

	"go.opentelemetry.io/otelc/pkg/hook"
)

//go:linkname getMu example.com/expwarn/svc.otelcVar_mu
func getMu() *sync.Mutex

//go:linkname getLegacy example.com/expwarn/svc.otelcVar_legacyOnly
func getLegacy() *sync.Mutex

func BeforeWork(_ hook.HookContext) {
	m := getMu()
	m.Lock()
	m.Unlock()
	println("hook-ok")
}
`)
	writeTestFile(t, appDir, "main.go", `package main

import "example.com/expwarn/svc"

func main() {
	svc.Work()
}
`)
	writeTestFile(t, appDir, "rules.yml", `version: "v1.2.0"

expose_svc:
  target: example.com/expwarn/svc
  do:
    - expose_vars:
        names:
          - mu

hook_work:
  target: example.com/expwarn/svc
  where:
    func: Work
  do:
    - inject_hooks:
        before: BeforeWork
        path: example.com/expwarn/hooks
`)

	bin := filepath.Join(appDir, "app")
	if util.IsWindows() {
		bin += ".exe"
	}
	cmd := exec.CommandContext(t.Context(), otelcPath, "go", "build", "-o", bin, ".")
	cmd.Dir = appDir
	cmd.Env = append(preparedBuildBaseEnvironment(), "GOWORK=off", "OTELC_RULES=rules.yml")
	buildOut, buildErr := cmd.CombinedOutput()
	require.NoError(t, buildErr, "build with dead-code stub must succeed:\n%s", buildOut)

	debugLog, readErr := os.ReadFile(filepath.Join(appDir, util.BuildTempDir, "debug.log"))
	require.NoError(t, readErr)
	assert.Contains(t, string(debugLog), "unexposed expose_vars symbol")
	assert.Contains(t, string(debugLog), "example.com/expwarn/svc.otelcVar_legacyOnly")

	runOut, runErr := exec.CommandContext(t.Context(), bin).CombinedOutput()
	require.NoError(t, runErr, string(runOut))
	assert.Equal(t, "hook-ok\nwork", strings.TrimSpace(string(runOut)))
}

func TestExposeVarsSetupRejectsInvalid(t *testing.T) {
	t.Parallel()

	paths := exposeVarsTestPaths(t)
	otelcPath, pkgReplace := paths.otelcPath, paths.pkgReplace

	cases := []struct {
		name    string
		varName string
		hookSrc string
		wantErr string
	}{
		{
			name:    "const rejected",
			varName: "version",
			wantErr: "is a const, not a package-level var",
		},
		{
			name:    "unexported type rejected",
			varName: "hidden",
			wantErr: "is unexported",
		},
		{
			name:    "hook linkname signature mismatch rejected",
			varName: "mu",
			hookSrc: `package hooks

import (
	"sync"
	_ "unsafe"

	"go.opentelemetry.io/otelc/pkg/hook"
)

//go:linkname getMu example.com/expfail/svc.otelcVar_mu
func getMu() sync.Mutex

func BeforeWork(_ hook.HookContext) {
	_ = getMu()
}
`,
			wantErr: "signature mismatch",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			appDir := t.TempDir()
			writeTestFile(t, appDir, "go.mod", "module example.com/expfail\n\ngo 1.25.0\n\n"+
				"require go.opentelemetry.io/otelc/pkg v0.0.0\n\n"+
				"replace go.opentelemetry.io/otelc/pkg => "+pkgReplace+"\n")
			writeTestFile(t, appDir, "svc/svc.go", `package svc

import "sync"

const version = "1.0"

type secret struct{ v int }

var (
	hidden secret
	mu     sync.Mutex
)

func Work() {}
`)
			writeTestFile(t, appDir, "main.go", `package main

import "example.com/expfail/svc"

func main() { svc.Work() }
`)

			rulesYML := `version: "v1.2.0"

expose_svc:
  target: example.com/expfail/svc
  do:
    - expose_vars:
        names:
          - ` + tc.varName + "\n"
			if tc.hookSrc != "" {
				writeTestFile(t, appDir, "hooks/hooks.go", tc.hookSrc)
				rulesYML += `
hook_work:
  target: example.com/expfail/svc
  where:
    func: Work
  do:
    - inject_hooks:
        before: BeforeWork
        path: example.com/expfail/hooks
`
			}
			writeTestFile(t, appDir, "rules.yml", rulesYML)

			bin := filepath.Join(appDir, "app")
			cmd := exec.CommandContext(t.Context(), otelcPath, "go", "build", "-o", bin, ".")
			cmd.Dir = appDir
			cmd.Env = append(preparedBuildBaseEnvironment(), "GOWORK=off", "OTELC_RULES=rules.yml")
			out, buildErr := cmd.CombinedOutput()
			require.Error(t, buildErr, "build must fail during setup:\n%s", out)
			assert.Contains(t, string(out), tc.wantErr)
		})
	}
}

func buildAndRunExposeVars(t *testing.T, otelcPath, appDir string) string {
	t.Helper()

	bin := filepath.Join(appDir, "app")
	if util.IsWindows() {
		bin += ".exe"
	}
	cmd := exec.CommandContext(t.Context(), otelcPath, "go", "build", "-o", bin, ".")
	cmd.Dir = appDir
	cmd.Env = append(preparedBuildBaseEnvironment(), "GOWORK=off", "OTELC_RULES=rules.yml")
	out, buildErr := cmd.CombinedOutput()
	require.NoError(t, buildErr, "build must succeed:\n%s", out)

	runOut, runErr := exec.CommandContext(t.Context(), bin).CombinedOutput()
	require.NoError(t, runErr, string(runOut))
	return strings.TrimSpace(string(runOut))
}
