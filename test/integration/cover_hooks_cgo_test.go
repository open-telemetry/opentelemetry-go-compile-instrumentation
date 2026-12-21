// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

//go:build integration && cgo

package test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

const coverHookedCgoSource = `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package lib

/*
static int base(void) { return 0; }
*/
import "C"

func Add(a, b int) int { return int(C.base()) + a + b }
`

func TestCoverTestAppliesHooksInCgoPackage(t *testing.T) {
	t.Parallel()
	otelcPath := coverOtelcPath(t)
	moduleDir := writeCoverHookModule(t, "Add", "BeforeAdd")
	require.NoError(t, os.Remove(filepath.Join(moduleDir, "lib", "lib.go")))
	writeTestFile(t, moduleDir, filepath.Join("lib", "cgo.go"), coverHookedCgoSource)

	plainOutput := goOutput(t, moduleDir, "test", "-count=1", "-v", "-cover", "./lib")
	env := append(os.Environ(), "OTELC_RULES=rules.yml")
	otelcOutput := runOtelcCommand(t, moduleDir, env, otelcPath,
		"go", "test", "-count=1", "-v", "-cover", "./lib")

	require.NotContains(t, plainOutput, "hook ran")
	require.Contains(t, otelcOutput, "hook ran")
	require.Equal(t, requireMatch(t, coverPercent, plainOutput), requireMatch(t, coverPercent, otelcOutput))
}
