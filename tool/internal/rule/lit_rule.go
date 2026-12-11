// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package rule

import (
	"encoding/json"
	"go/token"
	"regexp"
	"strings"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.yaml.in/yaml/v3"
)

// InstLitField represents a single field to set on a matched composite literal.
//
// At least one of Value or Wrap must be set. Unlike assign_value's mutually
// exclusive replace/wrap, both may be set together, because whether a field is
// present varies from one literal to the next.
type InstLitField struct {
	Name  string `json:"name"            yaml:"name"`
	Value string `json:"value,omitempty" yaml:"value,omitempty"`
	Wrap  string `json:"wrap,omitempty"  yaml:"wrap,omitempty"`
}

// InstLitRule represents a rule that sets fields on, or wraps, composite
// literals of a given struct type, wherever those literals are written.
//
// The struct_literal field uses the qualified format "package/path.TypeName",
// matching the convention of function_call. Unqualified literals of a type
// declared in the target package itself are not matched.
//
// Example rule:
//
//	mark_internal_transports:
//		target: "example.com/tracer"
//		struct_literal: "net/http.Transport"
//		field:
//		  - name: Internal
//		    value: "true"
//
// This transforms: &http.Transport{MaxIdleConns: 100}
// Into: &http.Transport{Internal: true, MaxIdleConns: 100}
type InstLitRule struct {
	InstBaseRule `yaml:",inline"`

	StructLiteral string          `json:"struct_literal" yaml:"struct_literal"`
	ImportPath    string          `json:"import-path"    yaml:"-"` // "net/http", parsed from StructLiteral
	TypeName      string          `json:"type-name"      yaml:"-"` // "Transport", parsed from StructLiteral
	Field         []*InstLitField `json:"field"          yaml:"field"`
	// Pointer and Value are wrap_literal templates for the whole literal:
	// Pointer for &T{...}, Value for T{...}. A form without a template is
	// left alone.
	Pointer string `json:"pointer,omitempty" yaml:"pointer,omitempty"`
	Value   string `json:"value,omitempty"   yaml:"value,omitempty"`
}

// typeNamePattern matches qualified type names like "net/http.Transport",
// mirroring funcNamePattern. Group 1 is the import path, group 2 the type name.
var typeNamePattern = regexp.MustCompile(`^(.+)\.([^\d\W]\w*)$`)

// NewInstLitRule constructs and validates an InstLitRule from its base fields,
// where selectors, and typed set_fields payload.
func NewInstLitRule(base InstBaseRule, where *yaml.Node, action *SetFieldsAction) (*InstLitRule, error) {
	if action == nil {
		return nil, ex.Newf("invalid literal rule %q: nil set_fields payload", base.Name)
	}
	return newInstLitRule(InstLitRule{
		InstBaseRule: base,
		Field:        action.Field,
	}, where)
}

// NewInstWrapLiteralRule constructs and validates an InstLitRule from its base
// fields, where selectors, and typed wrap_literal payload.
func NewInstWrapLiteralRule(base InstBaseRule, where *yaml.Node, action *WrapLiteralAction) (*InstLitRule, error) {
	if action == nil {
		return nil, ex.Newf("invalid literal rule %q: nil wrap_literal payload", base.Name)
	}
	return newInstLitRule(InstLitRule{
		InstBaseRule: base,
		Pointer:      action.Pointer,
		Value:        action.Value,
	}, where)
}

func newInstLitRule(r InstLitRule, where *yaml.Node) (*InstLitRule, error) {
	if err := decodeWhereSelectors(where, &r); err != nil {
		return nil, ex.Wrapf(err, "invalid literal rule %q", r.Name)
	}

	// Parse the qualified type name once at creation.
	matches := typeNamePattern.FindStringSubmatch(r.StructLiteral)
	if matches == nil {
		return nil, ex.Newf("invalid struct_literal format: %q (expected 'package/path.TypeName')", r.StructLiteral)
	}
	r.ImportPath = matches[1]
	r.TypeName = matches[2]

	if err := r.validate(); err != nil {
		return nil, ex.Wrapf(err, "invalid literal rule %q", r.Name)
	}
	return &r, nil
}

func (r *InstLitRule) validate() error {
	// StructLiteral format already validated in NewInstLitRule.
	if strings.TrimSpace(r.StructLiteral) == "" {
		return ex.Newf("struct_literal cannot be empty")
	}
	hasPointer := strings.TrimSpace(r.Pointer) != ""
	hasLitValue := strings.TrimSpace(r.Value) != ""
	if len(r.Field) == 0 && !hasPointer && !hasLitValue {
		return ex.Newf("set_fields must list at least one field, or wrap_literal must set pointer or value")
	}
	if hasPointer && !replacePlaceholderPattern.MatchString(r.Pointer) {
		return ex.Newf("pointer must contain {{ . }} placeholder (also accepts {{.}}, {{- . -}}, etc.)")
	}
	if hasLitValue && !replacePlaceholderPattern.MatchString(r.Value) {
		return ex.Newf("value must contain {{ . }} placeholder (also accepts {{.}}, {{- . -}}, etc.)")
	}
	seen := make(map[string]bool, len(r.Field))
	for i, f := range r.Field {
		if f == nil {
			return ex.Newf("field[%d] cannot be empty", i)
		}
		if strings.TrimSpace(f.Name) == "" {
			return ex.Newf("field[%d].name cannot be empty", i)
		}
		if !token.IsIdentifier(f.Name) {
			return ex.Newf("field[%d].name %q is not a valid Go identifier", i, f.Name)
		}
		// A composite literal cannot set a blank field.
		if f.Name == "_" {
			return ex.Newf("field[%d].name cannot be the blank identifier", i)
		}
		hasValue := strings.TrimSpace(f.Value) != ""
		hasWrap := strings.TrimSpace(f.Wrap) != ""
		if !hasValue && !hasWrap {
			return ex.Newf("field[%d] must set one of value or wrap", i)
		}
		if hasWrap && !replacePlaceholderPattern.MatchString(f.Wrap) {
			return ex.Newf(
				"field[%d].wrap must contain {{ . }} placeholder (also accepts {{.}}, {{- . -}}, etc.)", i,
			)
		}
		if seen[f.Name] {
			return ex.Newf("field %q is set more than once", f.Name)
		}
		seen[f.Name] = true
	}
	return nil
}

// UnmarshalJSON implements json.Unmarshaler to ensure derived fields are
// populated after JSON deserialization, which is how the rule set crosses from
// the setup phase to the instrument phase.
func (r *InstLitRule) UnmarshalJSON(data []byte) error {
	// Use a type alias to avoid infinite recursion
	type Alias InstLitRule
	aux := &struct {
		*Alias
	}{
		Alias: (*Alias)(r),
	}

	if err := json.Unmarshal(data, aux); err != nil {
		return err
	}

	if r.ImportPath == "" || r.TypeName == "" {
		matches := typeNamePattern.FindStringSubmatch(r.StructLiteral)
		if matches == nil {
			return ex.Newf("invalid struct_literal format: %q", r.StructLiteral)
		}
		r.ImportPath = matches[1]
		r.TypeName = matches[2]
	}

	return nil
}
