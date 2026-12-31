// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package testdata

import "go.opentelemetry.io/otelc/pkg/hook"

func StartBefore(ictx hook.HookContext, name string, port int) {}

func StartAfter(ictx hook.HookContext, s any, err error) {}
