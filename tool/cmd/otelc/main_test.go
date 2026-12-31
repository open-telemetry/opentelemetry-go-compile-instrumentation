// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

func BenchmarkOtelcStartup(b *testing.B) {
	ctx := b.Context()
	bin := filepath.Join(b.TempDir(), "otelc")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}

	if out, err := exec.CommandContext(ctx, "go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		b.Fatalf("go build otelc failed: %v\n%s", err, out)
	}

	info, err := os.Stat(bin)
	if err != nil {
		b.Fatalf("stat otelc binary failed: %v", err)
	}

	depsOut, err := exec.CommandContext(ctx, "go", "list", "-deps", ".").Output()
	if err != nil {
		b.Fatalf("go list -deps failed: %v", err)
	}
	depCount := 0
	for line := range bytes.Lines(depsOut) {
		if len(bytes.TrimSpace(line)) > 0 {
			depCount++
		}
	}

	const warmupRuns = 3
	for range warmupRuns {
		if err = exec.CommandContext(ctx, bin, "version").Run(); err != nil {
			b.Fatalf("warmup otelc version failed: %v", err)
		}
	}

	b.ResetTimer()
	for b.Loop() {
		if err = exec.CommandContext(ctx, bin, "version").Run(); err != nil {
			b.Fatalf("otelc version failed: %v", err)
		}
	}

	b.ReportMetric(float64(info.Size()), "binary-bytes")
	b.ReportMetric(float64(depCount), "dep-pkgs")
}
