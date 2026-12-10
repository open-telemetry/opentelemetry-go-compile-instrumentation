// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package testdata

import (
	_ "unsafe"

	"go.opentelemetry.io/otelc/pkg/hook"
)

func InitBefore(ctx hook.HookContext) {
	println("InitBefore")
}

func InitAfter(ctx hook.HookContext) {}
