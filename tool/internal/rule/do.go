// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package rule

import (
	"fmt"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.yaml.in/yaml/v3"
)

// The action types below are the typed payloads of each do modifier. They hold
// each modifier's write-intent fields and, together with WhereDef, form the
// structured surface a JSON-schema generator can reflect over. Their yaml/json
// tags mirror the concrete InstRule structs so constructors copy fields
// directly without a marshal round-trip.

// HookAction is the payload of the inject_hooks modifier (InstFuncRule).
type HookAction struct {
	Before string `json:"before,omitempty" yaml:"before,omitempty"`
	After  string `json:"after,omitempty"  yaml:"after,omitempty"`
	Path   string `json:"path,omitempty"   yaml:"path,omitempty"`
}

// CodeAction is the payload of the inject_code modifier (InstRawRule).
type CodeAction struct {
	Raw   string `json:"raw,omitempty"   yaml:"raw,omitempty"`
	Lang  string `json:"lang,omitempty"  yaml:"lang,omitempty"`
	Order int    `json:"order,omitempty" yaml:"order,omitempty"`
}

// CallAction is the payload of the wrap_call modifier (InstCallRule).
type CallAction struct {
	Replace      string   `json:"replace,omitempty"       yaml:"replace,omitempty"`
	AppendArgs   []string `json:"append_args,omitempty"   yaml:"append_args,omitempty"`
	VariadicType string   `json:"variadic_type,omitempty" yaml:"variadic_type,omitempty"`
}

// StructAction is the payload of the add_struct_fields modifier (InstStructRule).
type StructAction struct {
	NewField []*InstStructField `json:"new_field,omitempty" yaml:"new_field,omitempty"`
}

// FileAction is the payload of the add_file modifier (InstFileRule).
type FileAction struct {
	File string `json:"file,omitempty" yaml:"file,omitempty"`
	Path string `json:"path,omitempty" yaml:"path,omitempty"`
}

// DirectiveAction is the payload of the expand_directive modifier (InstDirectiveRule).
type DirectiveAction struct {
	Template string `json:"template,omitempty" yaml:"template,omitempty"`
	Order    int    `json:"order,omitempty"    yaml:"order,omitempty"`
}

// DeclAction is the payload of the assign_value modifier (InstDeclRule).
type DeclAction struct {
	Replace string `json:"replace,omitempty" yaml:"replace,omitempty"`
	Wrap    string `json:"wrap,omitempty"    yaml:"wrap,omitempty"`
}

// SetFieldsAction is the payload of the set_fields modifier (InstLitRule).
type SetFieldsAction struct {
	Field []*InstLitField `json:"field,omitempty" yaml:"field,omitempty"`
}

// WrapLiteralAction is the payload of the wrap_literal modifier (InstLitRule).
type WrapLiteralAction struct {
	Pointer string `json:"pointer,omitempty" yaml:"pointer,omitempty"`
	Value   string `json:"value,omitempty"   yaml:"value,omitempty"`
}

// DoDef is a single do entry: a discriminated union over the modifier types.
// Exactly one field is non-nil, and that field selects the rule type.
type DoDef struct {
	InjectHooks     *HookAction        `json:"inject_hooks,omitempty"      yaml:"inject_hooks,omitempty"`
	InjectCode      *CodeAction        `json:"inject_code,omitempty"       yaml:"inject_code,omitempty"`
	AddStructFields *StructAction      `json:"add_struct_fields,omitempty" yaml:"add_struct_fields,omitempty"`
	AddFile         *FileAction        `json:"add_file,omitempty"          yaml:"add_file,omitempty"`
	WrapCall        *CallAction        `json:"wrap_call,omitempty"         yaml:"wrap_call,omitempty"`
	ExpandDirective *DirectiveAction   `json:"expand_directive,omitempty"  yaml:"expand_directive,omitempty"`
	AssignValue     *DeclAction        `json:"assign_value,omitempty"      yaml:"assign_value,omitempty"`
	SetFields       *SetFieldsAction   `json:"set_fields,omitempty"        yaml:"set_fields,omitempty"`
	WrapLiteral     *WrapLiteralAction `json:"wrap_literal,omitempty"      yaml:"wrap_literal,omitempty"`
}

// count reports how many modifier fields are set.
func (d *DoDef) count() int {
	n := 0
	for _, set := range [...]bool{
		d.InjectHooks != nil,
		d.InjectCode != nil,
		d.AddStructFields != nil,
		d.AddFile != nil,
		d.WrapCall != nil,
		d.ExpandDirective != nil,
		d.AssignValue != nil,
		d.SetFields != nil,
		d.WrapLiteral != nil,
	} {
		if set {
			n++
		}
	}
	return n
}

// DoList is a rule's ordered do clause. Declaration order is preserved and is
// the order in which modifiers are applied.
type DoList []DoDef

// UnmarshalYAML accepts the two documented do shapes and produces the same
// ordered list for both:
//
//   - sequence of single-key modifier maps (canonical, supports N modifiers);
//   - a single-key map (sugar for a one-element sequence).
func (dl *DoList) UnmarshalYAML(node *yaml.Node) error {
	node = derefAlias(node)
	if node.Kind == yaml.SequenceNode {
		if len(node.Content) == 0 {
			return ex.Newf("do must not be empty")
		}
		list := make(DoList, 0, len(node.Content))
		for i, item := range node.Content {
			d, err := decodeDoEntry(item, fmt.Sprintf("do[%d]: ", i), false)
			if err != nil {
				return err
			}
			list = append(list, d)
		}
		*dl = list
		return nil
	}
	if node.Kind == yaml.MappingNode {
		if len(node.Content) == 0 {
			return ex.Newf("do must not be empty")
		}
		d, err := decodeDoEntry(node, "", true)
		if err != nil {
			return err
		}
		*dl = DoList{d}
		return nil
	}
	return ex.Newf("do must be a single-key map or a non-empty list of single-key modifier objects")
}

func decodeDoEntry(node *yaml.Node, prefix string, mapForm bool) (DoDef, error) {
	node = derefAlias(node)
	if node == nil || node.Kind != yaml.MappingNode {
		return DoDef{}, ex.Newf("%smust be a single-key modifier object", prefix)
	}
	if len(node.Content) != yamlPairStride {
		if mapForm {
			return DoDef{}, ex.Newf(
				"do must contain exactly one modifier key when written as a map; " +
					"use the sequence form for multiple modifiers",
			)
		}
		return DoDef{}, ex.Newf("%smust contain exactly one modifier key", prefix)
	}

	modifierName := node.Content[0].Value
	if !isValidModifier(modifierName) {
		return DoDef{}, ex.Newf("%sunsupported modifier %q", prefix, modifierName)
	}

	payload := derefAlias(node.Content[1])
	if payload == nil || payload.Kind != yaml.MappingNode {
		return DoDef{}, ex.Newf("%smodifier payload must be a map", prefix)
	}

	if err := validateDoPayload(prefix, modifierName, payload); err != nil {
		return DoDef{}, err
	}

	var d DoDef
	if err := node.Decode(&d); err != nil {
		if prefix != "" {
			return DoDef{}, ex.Wrapf(err, "%s", prefix)
		}
		return DoDef{}, ex.Wrap(err)
	}
	if d.count() != 1 {
		return DoDef{}, ex.Newf("%sunsupported modifier %q", prefix, modifierName)
	}
	return d, nil
}

// validateDoPayload checks for duplicate keys and validates the optional order
// field on a modifier payload. Only inject_code and expand_directive accept
// order, and its value must be an integer.
func validateDoPayload(prefix, modifierName string, payload *yaml.Node) error {
	seen := make(map[string]struct{}, len(payload.Content)/yamlPairStride)
	for i := 0; i+1 < len(payload.Content); i += yamlPairStride {
		key := payload.Content[i].Value
		if _, dup := seen[key]; dup {
			return ex.Newf("%smapping key %q already defined in %s", prefix, key, modifierName)
		}
		seen[key] = struct{}{}
		if key != orderField {
			continue
		}
		if !acceptsOrder(modifierName) {
			return ex.Newf("%smodifier %q does not accept order; only %q and %q accept it",
				prefix, modifierName, modifierInjectCode, modifierExpandDirective)
		}
		val := derefAlias(payload.Content[i+1])
		if val == nil || val.Kind != yaml.ScalarNode || val.Tag != "!!int" {
			got := ""
			if val != nil {
				got = val.Value
			}
			return ex.Newf("%sorder must be an integer, got %s", prefix, got)
		}
	}
	return nil
}
