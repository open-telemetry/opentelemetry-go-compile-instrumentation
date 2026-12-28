//go:build integration

// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package test

import (
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/test/testutil"
)

// TestRuleImportInFileWithStdVendoredImport adds an import to net/http, whose
// files import packages vendored in the standard library, such as
// golang.org/x/net/http/httpguts. The module does not require
// golang.org/x/net, so those packages only resolve inside the standard library.
func TestRuleImportInFileWithStdVendoredImport(t *testing.T) {
	t.Parallel()

	otelcPath, err := testutil.OtelcPath()
	require.NoError(t, err)
	otelcPath, err = filepath.Abs(otelcPath)
	require.NoError(t, err)

	moduleDir := t.TempDir()
	writeTestFile(t, moduleDir, "go.mod", "module example.com/otelc-std-vendored\n\ngo 1.25.0\n")
	writeTestFile(t, moduleDir, "main.go", `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"net/http"
)

func main() {
	if _, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://localhost", nil); err != nil {
		panic(err)
	}
}
`)
	writeTestFile(t, moduleDir, "rules.yml", `version: "v1.2.0"
announce_request:
  target: net/http
  where:
    func: NewRequestWithContext
  do:
    - inject_code:
        raw: 'rulefmt.Println("new request")'
  imports:
    rulefmt: fmt
`)

	app := filepath.Join(moduleDir, "app.exe")
	runOtelcCommand(t, moduleDir, nil, otelcPath, "--rules", "rules.yml", "go", "build", "-o", app, ".")
	output, err := exec.CommandContext(t.Context(), app).CombinedOutput()
	require.NoError(t, err, string(output))
	require.Equal(t, "new request\n", string(output))
}
