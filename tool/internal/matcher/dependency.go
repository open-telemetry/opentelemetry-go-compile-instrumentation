// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package matcher

import "fmt"

// Dependency describes a package compilation unit matched against rules.
type Dependency struct {
	ImportPath string
	Version    string
	Sources    []string
	CgoFiles   map[string]string
	IsTest     bool
}

func (d *Dependency) String() string {
	if d.Version == "" {
		return fmt.Sprintf("{%s: %v}", d.ImportPath, d.Sources)
	}
	return fmt.Sprintf("{%s@%s: %v}", d.ImportPath, d.Version, d.Sources)
}

// PkgImportKey identifies a package compilation unit in the direct-import map.
type PkgImportKey struct {
	ImportPath string
	IsTest     bool
	Dir        string
}
