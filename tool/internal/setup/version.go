// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package setup

import "go.opentelemetry.io/otelc/tool/internal/matcher"

const unresolvedVersionSkipMsg = matcher.UnresolvedVersionSkipMsg

func unresolvedVersionSkip(depVersion, ruleVersion string) bool {
	return matcher.UnresolvedVersionSkip(depVersion, ruleVersion)
}

func warnUnresolvedVersionSkip(warn func(string, ...any), depImportPath, versionRange string, attrs ...any) {
	matcher.WarnUnresolvedVersionSkip(warn, depImportPath, versionRange, attrs...)
}
