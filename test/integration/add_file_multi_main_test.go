// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/test/testutil"
	"go.opentelemetry.io/otelc/tool/util"
)

const multiMainHeader = `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

`

func addFileRule(name, hasFunc, file string) string {
	where := ""
	if hasFunc != "" {
		where = fmt.Sprintf("  where:\n    file:\n      has_func: %s\n", hasFunc)
	}
	return fmt.Sprintf(`%s:
  target: main
%s  do:
    - add_file:
        file: %s
        path: example.com/otelc-multi-main/extra
`, name, where, file)
}

func writeMultiMainModule(t *testing.T) string {
	t.Helper()
	moduleDir := t.TempDir()
	writeTestFile(t, moduleDir, "go.mod", "module example.com/otelc-multi-main\n\ngo 1.25.0\n")
	for name, function := range map[string]string{"api": "serve", "idle": "wait", "worker": "consume"} {
		writeTestFile(t, moduleDir, filepath.Join("cmd", name, "main.go"), multiMainHeader+fmt.Sprintf(`package main

import "fmt"

func %[2]s() { fmt.Println("main %[1]s") }

func main() { %[2]s() }
`, name, function))
	}
	writeTestFile(t, moduleDir, filepath.Join("cmd", "api", "main_test.go"), multiMainHeader+`package main

import "testing"

func TestServe(*testing.T) { serve() }
`)
	writeTestFile(t, moduleDir, filepath.Join("extra", "doc.go"), multiMainHeader+"package extra\n")
	for file, function := range map[string]string{"server.go": "serve", "consumer.go": "consume"} {
		writeTestFile(t, moduleDir, filepath.Join("extra", file), multiMainHeader+fmt.Sprintf(`//go:build ignore

package extra

import "fmt"

var _ = %[1]s

func init() { fmt.Println("added for %[1]s") }
`, function))
	}
	writeTestFile(t, moduleDir, filepath.Join("extra", "sdk.go"), multiMainHeader+`//go:build ignore

package extra

import "fmt"

func init() { fmt.Println("added sdk") }
`)
	return moduleDir
}

func runMultiMainBinary(t *testing.T, binDir, name string) string {
	t.Helper()
	bin := filepath.Join(binDir, name)
	if util.IsWindows() {
		bin += ".exe"
	}
	cmd := exec.CommandContext(t.Context(), bin)
	cmd.Env = append(os.Environ(), "GOCOVERDIR="+t.TempDir())
	out, err := cmd.Output()
	require.NoError(t, err)
	return string(out)
}

func TestAddFileRulesOfSeveralMainPackages(t *testing.T) {
	t.Parallel()
	otelcPath, err := testutil.OtelcPath()
	require.NoError(t, err)
	otelcPath, err = filepath.Abs(otelcPath)
	require.NoError(t, err)

	serverRule := addFileRule("add_server", "serve", "server.go")
	consumerRule := addFileRule("add_consumer", "consume", "consumer.go")
	sdkRule := addFileRule("add_sdk", "", "sdk.go")
	tests := []struct {
		name   string
		rules  string
		flags  []string
		api    string
		idle   string
		worker string
	}{
		{
			name:   "each main package gets its own file",
			rules:  serverRule + consumerRule,
			api:    "added for serve\nmain api\n",
			idle:   "main idle\n",
			worker: "added for consume\nmain worker\n",
		},
		{
			name:   "main packages without a match get no file",
			rules:  consumerRule,
			api:    "main api\n",
			idle:   "main idle\n",
			worker: "added for consume\nmain worker\n",
		},
		{
			name:   "a rule without where applies to every main package",
			rules:  sdkRule,
			api:    "added sdk\nmain api\n",
			idle:   "added sdk\nmain idle\n",
			worker: "added sdk\nmain worker\n",
		},
		{
			name:   "cover",
			rules:  serverRule + consumerRule,
			flags:  []string{"-cover"},
			api:    "added for serve\nmain api\n",
			idle:   "main idle\n",
			worker: "added for consume\nmain worker\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			moduleDir := writeMultiMainModule(t)
			writeTestFile(t, moduleDir, "rules.yml", tt.rules)
			env := append(os.Environ(), "OTELC_RULES=rules.yml", "GOCACHE="+t.TempDir())
			binDir := t.TempDir()
			args := append([]string{"go", "build"}, tt.flags...)
			args = append(args, "-o", binDir+string(filepath.Separator), "./cmd/...")

			runOtelcCommand(t, moduleDir, env, otelcPath, args...)

			require.Equal(t, tt.api, runMultiMainBinary(t, binDir, "api"))
			require.Equal(t, tt.idle, runMultiMainBinary(t, binDir, "idle"))
			require.Equal(t, tt.worker, runMultiMainBinary(t, binDir, "worker"))
		})
	}
}

func TestAddFileRulesOfSeveralMainPackagesWithWarmCache(t *testing.T) {
	t.Parallel()
	otelcPath, err := testutil.OtelcPath()
	require.NoError(t, err)
	otelcPath, err = filepath.Abs(otelcPath)
	require.NoError(t, err)
	moduleDir := writeMultiMainModule(t)
	writeTestFile(t, moduleDir, "rules.yml", addFileRule("add_consumer", "consume", "consumer.go"))
	env := append(os.Environ(), "OTELC_RULES=rules.yml", "GOCACHE="+t.TempDir())
	want := map[string]string{
		"api":    "main api\n",
		"idle":   "main idle\n",
		"worker": "added for consume\nmain worker\n",
	}

	for _, target := range []string{"worker", "...", "api"} {
		binDir := t.TempDir()
		runOtelcCommand(t, moduleDir, env, otelcPath,
			"go", "build", "-o", binDir+string(filepath.Separator), "./cmd/"+target)
		names := []string{target}
		if target == "..." {
			names = []string{"api", "idle", "worker"}
		}
		for _, name := range names {
			require.Equal(t, want[name], runMultiMainBinary(t, binDir, name), "after building %s", target)
		}
	}
}

func TestAddFileRulesSkipTestMainWithCover(t *testing.T) {
	t.Parallel()
	otelcPath := coverOtelcPath(t)
	for _, tt := range []struct {
		name  string
		rules string
		sdk   bool
	}{
		{name: "rule for one main package", rules: addFileRule("add_consumer", "consume", "consumer.go")},
		{name: "rule without where", rules: addFileRule("add_sdk", "", "sdk.go"), sdk: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			moduleDir := writeMultiMainModule(t)
			writeTestFile(t, moduleDir, "rules.yml", tt.rules)
			env := append(os.Environ(), "OTELC_RULES=rules.yml", "GOCACHE="+t.TempDir())

			output := runOtelcCommand(
				t,
				moduleDir,
				env,
				otelcPath,
				"go",
				"test",
				"-count=1",
				"-v",
				"-cover",
				"./cmd/...",
			)

			require.Contains(t, output, "--- PASS: TestServe")
			require.NotContains(t, output, "added for consume")
			if tt.sdk {
				require.Contains(t, output, "added sdk")
			}
		})
	}
}
