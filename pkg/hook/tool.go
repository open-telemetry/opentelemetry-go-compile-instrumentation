// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package hook

const defaultToolName = "opentelemetry-go-compile-instrumentation"

// embeddedToolName and embeddedToolVersion are set by otelc's link-time -X
// flags. Keeping them in pkg/hook gives injected hook code a stable bridge to
// the compile-time probe identity without runtime allocations or AST rewriting.
var (
	embeddedToolName    string
	embeddedToolVersion string
)

// ToolName returns the compile-time instrumentation tool name embedded by
// otelc, defaulting to "opentelemetry-go-compile-instrumentation" when no
// override was linked in.
func ToolName() string {
	if embeddedToolName != "" {
		return embeddedToolName
	}
	return defaultToolName
}

// ToolVersion returns the compile-time otelc version embedded at link time,
// or an empty string when the binary was built without linker injection.
func ToolVersion() string {
	return embeddedToolVersion
}
