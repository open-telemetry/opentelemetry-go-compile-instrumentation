// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"os"

	"go.opentelemetry.io/otelc/tool/distro"
	"go.opentelemetry.io/otelc/tool/ex"
)

func main() {
	d, err := distro.NewDistribution()
	if err != nil {
		ex.Fatal(err)
	}
	os.Exit(distro.Main(context.Background(), os.Args, d))
}
