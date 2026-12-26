// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package instrument

import (
	"path/filepath"

	"go.opentelemetry.io/otelc/tool/util"
)

// instrumentedDir returns the directory where this compile writes the
// instrumented copies of its source files and generated files such as
// otelc.globals.go. Packages compile in parallel, and files from different
// packages can share a base name (util.go, otelc.globals.go), so each package
// must write into a directory of its own.
//
// Up to Go 1.27 the compile action's -o is the package's own directory
// ($WORK/bNNN/_pkg_.a). Go 1.28 writes every package's export data to one
// shared $WORK/export directory (-o $WORK/export/bNNN.a) and passes the
// package's object file, in its own directory, as -linkobj
// ($WORK/bNNN/_go_.o). Prefer the directory of -linkobj when the compiler
// passes it, and fall back to the work directory from -o otherwise.
func (ip *instrumentPhase) instrumentedDir() string {
	if linkObj := util.FindFlagValue(ip.compileArgs, "-linkobj"); linkObj != "" {
		return filepath.Dir(linkObj)
	}
	return ip.workDir
}
