// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package hook

import "testing"

func TestToolNameDefault(t *testing.T) {
	if got := ToolName(); got != defaultToolName {
		t.Fatalf("ToolName() = %q, want %q", got, defaultToolName)
	}
}

func TestToolVersionEmptyWithoutLinkerValue(t *testing.T) {
	if got := ToolVersion(); got != "" {
		t.Fatalf("ToolVersion() = %q, want empty", got)
	}
}

func TestToolIdentityReflectsEmbeddedValues(t *testing.T) {
	origName, origVersion := embeddedToolName, embeddedToolVersion
	t.Cleanup(func() {
		embeddedToolName = origName
		embeddedToolVersion = origVersion
	})

	embeddedToolName = "custom-distro"
	embeddedToolVersion = "v1.2.3"

	if got := ToolName(); got != "custom-distro" {
		t.Fatalf("ToolName() = %q, want %q", got, "custom-distro")
	}
	if got := ToolVersion(); got != "v1.2.3" {
		t.Fatalf("ToolVersion() = %q, want %q", got, "v1.2.3")
	}
}
