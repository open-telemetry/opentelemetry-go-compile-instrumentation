// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

// Package distro runs the otelc command-line interface.
//
// [Main] is the process entrypoint. A [Distribution] built by [NewDistribution]
// with no options keeps the default otelc behavior. Distribution settings other
// than the defaults are applied in a later rollout step of ADR 0011.
package distro

import (
	"context"

	"go.opentelemetry.io/otelc/tool/ex"
)

const defaultName = "otelc"

// Option configures a [Distribution].
type Option func(*Distribution) error

// Distribution holds the settings of one otelc-compatible binary.
// Fields are unexported so new options can be added without breaking callers.
type Distribution struct {
	name string
}

// NewDistribution returns a Distribution configured by opts.
// With no options, the result matches the default otelc binary.
func NewDistribution(opts ...Option) (Distribution, error) {
	d := Distribution{name: defaultName}
	for _, opt := range opts {
		if opt == nil {
			return Distribution{}, ex.New("nil distribution option")
		}
		if err := opt(&d); err != nil {
			return Distribution{}, err
		}
	}
	if d.name == "" {
		d.name = defaultName
	}
	return d, nil
}

// Main runs the otelc CLI and returns the process exit code.
//
// args follows the os.Args convention: args[0] is the program name.
// Main owns process-level lifecycle, including GOFLAGS and OTELC_* setup,
// signal handling, and stdio. It is not safe for concurrent in-process calls.
//
// A zero Distribution is treated as the default otelc configuration.
func Main(ctx context.Context, args []string, d Distribution) int {
	name := d.name
	if name == "" {
		name = defaultName
	}
	return run(ctx, args, name)
}
