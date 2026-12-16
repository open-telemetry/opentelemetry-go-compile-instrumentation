// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package registry

import (
	"regexp"

	"golang.org/x/mod/module"

	"go.opentelemetry.io/otelc/tool/ex"
)

var registryHashPattern = regexp.MustCompile(`^[0-9a-f]{12}$`)

// ValidateRegistryHash verifies that h is a 12-character lowercase hex string.
func ValidateRegistryHash(h string) error {
	if !registryHashPattern.MatchString(h) {
		return ex.Newf("invalid registry_hash %q: must match ^[0-9a-f]{12}$", h)
	}
	return nil
}

// ValidateInstrumentation checks that an instrumentation entry has valid module
// coordinates and safe target_module syntax.
func ValidateInstrumentation(inst Instrumentation) error {
	if err := module.Check(inst.Module.Path, inst.Module.Version); err != nil {
		return ex.Wrapf(err, "invalid module %q@%q", inst.Module.Path, inst.Module.Version)
	}
	if module.IsPseudoVersion(inst.Module.Version) {
		return ex.Newf("invalid module %q@%q: pseudo-versions are not allowed", inst.Module.Path, inst.Module.Version)
	}
	if inst.TargetModule != "" {
		if err := module.CheckImportPath(inst.TargetModule); err != nil {
			return ex.Wrapf(err, "invalid target_module %q", inst.TargetModule)
		}
	}
	return nil
}
