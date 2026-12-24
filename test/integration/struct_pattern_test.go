// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStructPatternSelectorEndToEnd(t *testing.T) {
	t.Parallel()

	binName := "otelc"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	otelcPath, err := filepath.Abs(filepath.Join("..", "..", binName))
	require.NoError(t, err)

	dir := t.TempDir()
	writeTestFile(t, dir, "go.mod", "module example.com/struct-pattern\n\ngo 1.26.0\n")
	writeTestFile(t, dir, filepath.Join("lib", "types.go"), `package lib

import "io"

var _ io.Closer = (*Conn)(nil)

type Conn struct{ Name string }
type ValConn struct{ Name string }
type Plain struct{ Name string }
type Box[T any] struct{ Value T }
type hiddenCloser struct{}
`)
	writeTestFile(t, dir, filepath.Join("lib", "methods.go"), `package lib

func (*Conn) Close() error         { return nil }
func (ValConn) Close() error       { return nil }
func (*Box[T]) Close() error       { return nil }
func (*hiddenCloser) Close() error { return nil }
`)
	writeTestFile(t, dir, filepath.Join("lib", "plain.go"), `package lib

type OtherPlain struct{ ID int }
`)
	writeTestFile(t, dir, "main.go", `package main

import (
	"fmt"
	_ "unsafe"

	"example.com/struct-pattern/lib"
)

//go:linkname getConnState example.com/struct-pattern/lib.otelcGet_Conn_otelState
func getConnState(*lib.Conn) any

//go:linkname setConnState example.com/struct-pattern/lib.otelcSet_Conn_otelState
func setConnState(*lib.Conn, any)

//go:linkname getValConnState example.com/struct-pattern/lib.otelcGet_ValConn_otelState
func getValConnState(*lib.ValConn) any

//go:linkname setValConnState example.com/struct-pattern/lib.otelcSet_ValConn_otelState
func setValConnState(*lib.ValConn, any)

//go:linkname getPlainTag example.com/struct-pattern/lib.otelcGet_Plain_otelExportedTag
func getPlainTag(*lib.Plain) any

//go:linkname setPlainTag example.com/struct-pattern/lib.otelcSet_Plain_otelExportedTag
func setPlainTag(*lib.Plain, any)

func main() {
	c := &lib.Conn{Name: "ptr"}
	setConnState(c, "conn-ok")
	v := &lib.ValConn{Name: "val"}
	setValConnState(v, "val-ok")
	p := &lib.Plain{Name: "plain"}
	setPlainTag(p, "plain-ok")
	_ = lib.Box[int]{Value: 7}
	_ = lib.OtherPlain{ID: 1}
	fmt.Printf("%v %v %v\n", getConnState(c), getValConnState(v), getPlainTag(p))
}
`)
	writeTestFile(t, dir, "rules.yml", `version: "v1.2.0"

tag_exported_closers:
  target: example.com/struct-pattern/lib
  where:
    struct:
      exported: true
      implements: io.Closer
  do:
    - add_struct_fields:
        new_field:
          - name: otelState
            type: any
            accessors: true

tag_all_exported:
  target: example.com/struct-pattern/lib
  where:
    struct:
      exported: true
  do:
    - add_struct_fields:
        new_field:
          - name: otelExportedTag
            type: any
            accessors: true
`)

	outBin := filepath.Join(dir, "app")
	if runtime.GOOS == "windows" {
		outBin += ".exe"
	}
	env := append(os.Environ(), "OTELC_RULES=rules.yml", "OTELC_DEBUG=1")
	runOtelcCommand(t, dir, env, otelcPath, "go", "build", "-o", outBin, ".")

	runOut, err := exec.CommandContext(t.Context(), outBin).CombinedOutput()
	require.NoError(t, err, "running instrumented binary failed:\n%s", runOut)
	assert.Equal(t, "conn-ok val-ok plain-ok\n", string(runOut))

	debugDir := filepath.Join(dir, ".otelc-build", "debug", "example_com_struct-pattern_lib")
	type decisionRow struct {
		Rule    string   `json:"rule"`
		Matched bool     `json:"matched"`
		Reason  string   `json:"reason"`
		Structs []string `json:"structs"`
	}
	readDecisions := func(name string) map[string]decisionRow {
		raw, readErr := os.ReadFile(filepath.Join(debugDir, name))
		require.NoError(t, readErr)
		byRule := make(map[string]decisionRow)
		for line := range strings.Lines(strings.TrimSpace(string(raw))) {
			var row decisionRow
			require.NoError(t, json.Unmarshal([]byte(line), &row))
			require.NotContains(t, byRule, row.Rule, "duplicate decision row")
			byRule[row.Rule] = row
		}
		return byRule
	}

	typesRows := readDecisions("types.go.matches.jsonl")
	assert.Equal(t, decisionRow{
		Rule:    "tag_exported_closers",
		Matched: true,
		Structs: []string{"Conn", "ValConn"},
	}, typesRows["tag_exported_closers"])
	assert.Equal(t, decisionRow{
		Rule:    "tag_all_exported",
		Matched: true,
		Structs: []string{"Conn", "ValConn", "Plain"},
	}, typesRows["tag_all_exported"])

	plainRows := readDecisions("plain.go.matches.jsonl")
	assert.Equal(t, decisionRow{
		Rule:    "tag_exported_closers",
		Matched: false,
		Reason:  "no_joinpoint",
	}, plainRows["tag_exported_closers"])
	assert.Equal(t, decisionRow{
		Rule:    "tag_all_exported",
		Matched: true,
		Structs: []string{"OtherPlain"},
	}, plainRows["tag_all_exported"])
}
