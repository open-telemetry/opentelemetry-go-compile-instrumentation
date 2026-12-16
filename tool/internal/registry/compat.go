// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package registry

import (
	"context"
	goversion "go/version"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"golang.org/x/mod/modfile"

	"go.opentelemetry.io/otelc/tool/internal/rule"
)

// NormalizeGoVersion strips any leading "go" prefix and surrounding whitespace.
func NormalizeGoVersion(v string) string {
	return strings.TrimPrefix(strings.TrimSpace(v), "go")
}

// IsGoVersionCompatible reports whether projectGoVersion satisfies minGoVersion.
// An empty minGoVersion or empty/unknown projectGoVersion is treated as compatible.
func IsGoVersionCompatible(projectGoVersion, minGoVersion string) bool {
	minNorm := NormalizeGoVersion(minGoVersion)
	if minNorm == "" {
		return true
	}
	projNorm := NormalizeGoVersion(projectGoVersion)
	if projNorm == "" {
		return true
	}
	minVer := "go" + minNorm
	projVer := "go" + projNorm
	if !goversion.IsValid(minVer) {
		return false
	}
	if !goversion.IsValid(projVer) {
		return true
	}
	return goversion.Compare(projVer, minVer) >= 0
}

// IsOtelcVersionCompatible reports whether otelcVersion satisfies minOtelcVersion.
func IsOtelcVersionCompatible(otelcVersion, minOtelcVersion string) bool {
	if minOtelcVersion == "" {
		return true
	}
	return rule.CheckVersion(otelcVersion, minOtelcVersion) == nil
}

// IsReleaseCompatible reports whether rel is compatible with the given otelc and project Go versions.
func IsReleaseCompatible(rel CatalogRelease, otelcVersion, projectGoVersion string) bool {
	return IsOtelcVersionCompatible(otelcVersion, rel.MinOtelcVersion) &&
		IsGoVersionCompatible(projectGoVersion, rel.MinGoVersion)
}

// FilterCompatibleInstrumentations returns only instrumentations compatible with
// otelcVersion and projectGoVersion.
func FilterCompatibleInstrumentations(
	insts []Instrumentation,
	otelcVersion, projectGoVersion string,
) []Instrumentation {
	out := make([]Instrumentation, 0, len(insts))
	for _, inst := range insts {
		if IsOtelcVersionCompatible(otelcVersion, inst.OtelcMinVersion) &&
			IsGoVersionCompatible(projectGoVersion, inst.GoMinVersion) {
			out = append(out, inst)
		}
	}
	return out
}

// DetectProjectGoVersion detects the Go compiler version via `go env GOVERSION`
// in dir (falling back to go.mod if `go env GOVERSION` fails or is invalid),
// normalized without a "go" prefix.
func DetectProjectGoVersion(ctx context.Context, dir string) string {
	cmd := exec.CommandContext(ctx, "go", "env", "GOVERSION")
	if dir != "" {
		cmd.Dir = dir
	}
	if out, err := cmd.Output(); err == nil {
		if v := NormalizeGoVersion(string(out)); v != "" && goversion.IsValid("go"+v) {
			return v
		}
	}
	return detectGoModVersion(dir)
}

func detectGoModVersion(dir string) string {
	if dir == "" {
		return ""
	}
	goModPath := filepath.Join(dir, "go.mod")
	data, err := os.ReadFile(goModPath)
	if err != nil {
		return ""
	}
	f, parseErr := modfile.ParseLax(goModPath, data, nil)
	if parseErr != nil || f.Go == nil {
		return ""
	}
	return NormalizeGoVersion(f.Go.Version)
}
