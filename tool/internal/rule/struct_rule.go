// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package rule

import (
	"go/token"
	"strings"

	"go.opentelemetry.io/otelc/tool/ex"
)

// InstStructField represents a single field to be added to a struct.
//
// When Accessors is set, otelc also adds a getter and a setter for the field
// to the target package and exports them with //go:linkname, so a hook
// package that compiles against the uninstrumented package can still read
// and write the field. See StructFieldGetterName and StructFieldSetterName.
type InstStructField struct {
	Name      string `json:"name"                yaml:"name"`
	Type      string `json:"type"                yaml:"type"`
	Accessors bool   `json:"accessors,omitempty" yaml:"accessors,omitempty"`
}

// StructFieldGetterName returns the name of the getter otelc adds for field
// on structName when the field asks for accessors. Its linkname symbol is
// util.LinknameSymbolPrefix of the target package's import path, then "." and
// this name, so for gopkg.in/yaml.v3 the prefix is gopkg.in/yaml%2ev3. The raw
// import path only works when its last element has no dot.
func StructFieldGetterName(structName, field string) string {
	return "otelcGet_" + structName + "_" + field
}

// StructFieldSetterName returns the name of the setter otelc adds for field
// on structName when the field asks for accessors. Its linkname symbol is
// util.LinknameSymbolPrefix of the target package's import path, then "." and
// this name, so for gopkg.in/yaml.v3 the prefix is gopkg.in/yaml%2ev3. The raw
// import path only works when its last element has no dot.
func StructFieldSetterName(structName, field string) string {
	return "otelcSet_" + structName + "_" + field
}

// InstStructRule represents a rule that adds new fields to a target struct.
// For example, to inject a custom field into a struct:
//
//	add_new_field:
//	  target: main
//	  struct: MyStruct
//	  new_field:
//	    - name: NewField
//	      type: string
type InstStructRule struct {
	InstBaseRule `yaml:",inline"`

	Struct   string             `json:"struct"    yaml:"struct"`
	NewField []*InstStructField `json:"new_field" yaml:"new_field"`
}

// NewInstStructRule loads and validates an InstStructRule from YAML data.
func NewInstStructRule(data []byte, name string) (*InstStructRule, error) {
	var r InstStructRule
	if err := decodeRuleYAML(data, &r); err != nil {
		return nil, err
	}
	if r.Name == "" {
		r.Name = name
	}
	if err := r.validate(); err != nil {
		return nil, ex.Wrapf(err, "invalid struct rule")
	}
	return &r, nil
}

func (r *InstStructRule) validate() error {
	if strings.TrimSpace(r.Struct) == "" {
		return ex.Newf("struct cannot be empty")
	}
	seen := make(map[string]bool, len(r.NewField))
	for i, f := range r.NewField {
		if f == nil {
			return ex.Newf("new_field[%d] cannot be empty", i)
		}
		if strings.TrimSpace(f.Name) == "" {
			return ex.Newf("new_field[%d].name cannot be empty", i)
		}
		if !token.IsIdentifier(f.Name) {
			return ex.Newf("new_field[%d].name %q is not a valid Go identifier", i, f.Name)
		}
		if strings.TrimSpace(f.Type) == "" {
			return ex.Newf("new_field[%d].type cannot be empty", i)
		}
		if f.Accessors && f.Name == "_" {
			return ex.Newf("new_field[%d] cannot have accessors: a blank field cannot be read or written", i)
		}
		// Go allows a struct to declare the blank identifier as a field name
		// any number of times (e.g. padding fields), so "_" is exempt here.
		if f.Name != "_" {
			if seen[f.Name] {
				return ex.Newf("new_field %q is declared more than once", f.Name)
			}
			seen[f.Name] = true
		}
	}
	return nil
}
