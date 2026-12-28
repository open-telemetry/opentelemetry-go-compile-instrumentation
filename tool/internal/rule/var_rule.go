// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package rule

import (
	"go/token"
	"maps"
	"slices"
	"strings"

	"go.opentelemetry.io/otelc/tool/ex"
)

// ResolvedVar holds the type information setup resolved for one variable in
// InstVarRule.Names. It is populated during setup and serialized into
// matched.json for the instrument phase, never read from YAML.
// Type is a Go type expression whose package qualifiers are keys of Imports,
// and the instrument phase rewrites each qualifier to an import alias.
type ResolvedVar struct {
	Name    string            `json:"name"`
	Type    string            `json:"type"`
	Imports map[string]string `json:"imports,omitempty"`
}

// VarGetterPrefix is the symbol prefix for generated expose_vars getters.
const VarGetterPrefix = "otelcVar_"

// VarGetterName returns the name of the getter otelc adds for an exposed
// package-level variable. See docs/rules.md and util.LinknameSymbolPrefix
// for the symbol hooks link to.
func VarGetterName(varName string) string {
	return VarGetterPrefix + varName
}

// InstVarRule represents a rule that exposes unexported package-level
// variables of the target package to hooks via //go:linkname getter functions.
//
//	expose_http_vars:
//	  target: net/http
//	  do:
//	    - expose_vars:
//	        names:
//	          - defaultClient
//	          - mu
type InstVarRule struct {
	InstBaseRule `yaml:",inline"`

	Names        []string      `json:"names"                   yaml:"names"`
	ResolvedVars []ResolvedVar `json:"resolved_vars,omitempty" yaml:"-"`
	// TargetFile is the target package's first source file. Setup uses it to
	// match the package compile and find its directory. The rule does not target it.
	TargetFile string `json:"target_file,omitempty" yaml:"-"`
}

// NewInstVarRule loads and validates an InstVarRule from YAML data.
func NewInstVarRule(data []byte, name string) (*InstVarRule, error) {
	var r InstVarRule
	if err := decodeRuleYAML(data, &r); err != nil {
		return nil, err
	}
	if r.Name == "" {
		r.Name = name
	}
	if err := r.validate(); err != nil {
		return nil, ex.Wrapf(err, "invalid var rule")
	}
	return &r, nil
}

// Clone returns a copy of r with independent Names and ResolvedVars slices so
// a rule matched against multiple target packages can record per-package
// resolved types without aliasing.
func (r *InstVarRule) Clone() *InstVarRule {
	c := *r
	c.Names = slices.Clone(r.Names)
	if len(r.ResolvedVars) > 0 {
		c.ResolvedVars = make([]ResolvedVar, len(r.ResolvedVars))
		for i, rv := range r.ResolvedVars {
			rv.Imports = maps.Clone(rv.Imports)
			c.ResolvedVars[i] = rv
		}
	}
	return &c
}

func (r *InstVarRule) validate() error {
	if len(r.Names) == 0 {
		return ex.Newf("names cannot be empty")
	}
	seen := make(map[string]bool, len(r.Names))
	for i, name := range r.Names {
		if strings.TrimSpace(name) == "" {
			return ex.Newf("names[%d] cannot be empty", i)
		}
		if !token.IsIdentifier(name) {
			return ex.Newf("names[%d] %q is not a valid Go identifier", i, name)
		}
		if name == "_" {
			return ex.Newf("names[%d] cannot be the blank identifier %q", i, "_")
		}
		if seen[name] {
			return ex.Newf("names entry %q is declared more than once", name)
		}
		seen[name] = true
	}
	return nil
}
