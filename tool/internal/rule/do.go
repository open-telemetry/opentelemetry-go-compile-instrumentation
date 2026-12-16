// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package rule

import (
	"fmt"

	"go.yaml.in/yaml/v3"

	"go.opentelemetry.io/otelc/tool/ex"
)

// HookAction is the typed payload for the inject_hooks do modifier.
type HookAction struct {
	Before string `yaml:"before"`
	After  string `yaml:"after"`
	Path   string `yaml:"path"`
}

// CodeAction is the typed payload for the inject_code do modifier.
type CodeAction struct {
	Raw   string `yaml:"raw"`
	Lang  string `yaml:"lang"`
	Order int    `yaml:"order"`
}

// CallAction is the typed payload for the wrap_call do modifier.
type CallAction struct {
	Replace      string   `yaml:"replace"`
	AppendArgs   []string `yaml:"append_args"`
	VariadicType string   `yaml:"variadic_type"`
}

// StructAction is the typed payload for the add_struct_fields do modifier.
type StructAction struct {
	NewField []*InstStructField `yaml:"new_field"`
}

// FileAction is the typed payload for the add_file do modifier.
type FileAction struct {
	File string `yaml:"file"`
	Path string `yaml:"path"`
}

// DirectiveAction is the typed payload for the expand_directive do modifier.
type DirectiveAction struct {
	Template string `yaml:"template"`
	Order    int    `yaml:"order"`
}

// DeclAction is the typed payload for the assign_value do modifier.
type DeclAction struct {
	Replace string `yaml:"replace"`
	Wrap    string `yaml:"wrap"`
}

// SetFieldsAction is the typed payload for the set_fields do modifier.
type SetFieldsAction struct {
	Field []*InstLitField `yaml:"field"`
}

// WrapLiteralAction is the typed payload for the wrap_literal do modifier.
type WrapLiteralAction struct {
	Pointer string `yaml:"pointer"`
	Value   string `yaml:"value"`
}

// DoDef is the discriminated union of all registered do modifiers. Exactly one
// pointer field is populated after decoding a single do entry, so the modifier
// name directly selects the rule type to construct.
type DoDef struct {
	InjectHooks     *HookAction        `yaml:"inject_hooks,omitempty"`
	InjectCode      *CodeAction        `yaml:"inject_code,omitempty"`
	AddStructFields *StructAction      `yaml:"add_struct_fields,omitempty"`
	AddFile         *FileAction        `yaml:"add_file,omitempty"`
	WrapCall        *CallAction        `yaml:"wrap_call,omitempty"`
	ExpandDirective *DirectiveAction   `yaml:"expand_directive,omitempty"`
	AssignValue     *DeclAction        `yaml:"assign_value,omitempty"`
	SetFields       *SetFieldsAction   `yaml:"set_fields,omitempty"`
	WrapLiteral     *WrapLiteralAction `yaml:"wrap_literal,omitempty"`
}

// DoList is the ordered sequence of modifiers declared under a rule's do key.
// UnmarshalYAML accepts both the canonical sequence form (`do: - inject_hooks: ...`)
// and the single-modifier map shorthand (`do: inject_hooks: ...`).
type DoList []DoDef

// UnmarshalYAML decodes either a YAML sequence of single-key modifier maps or
// a single-key modifier map into a DoList, validating modifier names, payload
// shapes, payload keys, duplicate keys, and order constraints.
func (dl *DoList) UnmarshalYAML(node *yaml.Node) error {
	node = resolveAlias(node)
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

func decodeDoEntry(node *yaml.Node, prefix string, isMapForm bool) (DoDef, error) {
	node = resolveAlias(node)
	if node.Kind != yaml.MappingNode {
		return DoDef{}, ex.Newf("%smust be a single-key modifier object", prefix)
	}
	if err := checkDuplicateMappingKeys(node, keyDo); err != nil {
		return DoDef{}, err
	}
	entries := mappingEntries(node)
	if len(entries) != 1 {
		if isMapForm {
			return DoDef{}, ex.Newf(
				"do must contain exactly one modifier key when written as a map; " +
					"use the sequence form for multiple modifiers",
			)
		}
		return DoDef{}, ex.Newf("%smust contain exactly one modifier key", prefix)
	}

	modName := entries[0].key.Value
	payload := resolveAlias(entries[0].val)

	if !isValidModifier(modName) {
		if suggestion := suggestName(modName, validModifierStrings()); suggestion != "" {
			return DoDef{}, ex.Newf("%sunsupported modifier %q (did you mean %q?)", prefix, modName, suggestion)
		}
		return DoDef{}, ex.Newf("%sunsupported modifier %q", prefix, modName)
	}
	if payload == nil || payload.Kind != yaml.MappingNode {
		if isMapForm {
			return DoDef{}, ex.Newf("do modifier payload must be a map")
		}
		return DoDef{}, ex.Newf("%smodifier payload must be a map", prefix)
	}

	if err := validateModifierPayload(prefix, modName, payload); err != nil {
		return DoDef{}, err
	}

	var def DoDef
	if err := decodeModifierPayload(modifier(modName), payload, &def); err != nil {
		return DoDef{}, err
	}
	return def, nil
}

func validateModifierPayload(prefix, modName string, payload *yaml.Node) error {
	if err := checkDuplicateMappingKeys(payload, modName); err != nil {
		return err
	}

	spec, _ := lookupModifierSchema(modifier(modName))
	for _, entry := range mappingEntries(payload) {
		if entry.key.Value != orderField {
			continue
		}
		if !acceptsOrder(modName) {
			return ex.Newf("%smodifier %q does not accept order; only %q and %q accept it",
				prefix, modName, modifierInjectCode, modifierExpandDirective)
		}
		val := resolveAlias(entry.val)
		if val == nil || val.Kind != yaml.ScalarNode || val.Tag != yamlTagInt {
			v := ""
			if val != nil {
				v = val.Value
			}
			return ex.Newf("%sorder must be an integer, got %v", prefix, v)
		}
	}

	if err := checkMappingKeys(payload, spec.payloadKeys, modifierActionTypeName(modifier(modName))); err != nil {
		return err
	}
	for _, entry := range mappingEntries(payload) {
		switch entry.key.Value {
		case fieldNewField:
			if err := checkSequenceItemKeys(entry.val, structFieldKeys(), "rule.InstStructField"); err != nil {
				return err
			}
		case fieldField:
			if err := checkSequenceItemKeys(entry.val, litFieldKeys(), "rule.InstLitField"); err != nil {
				return err
			}
		}
	}
	return nil
}

func modifierActionTypeName(m modifier) string {
	switch m {
	case modifierInjectHooks:
		return "rule.HookAction"
	case modifierInjectCode:
		return "rule.CodeAction"
	case modifierAddStructFields:
		return "rule.StructAction"
	case modifierAddFile:
		return "rule.FileAction"
	case modifierWrapCall:
		return "rule.CallAction"
	case modifierExpandDirective:
		return "rule.DirectiveAction"
	case modifierAssignValue:
		return "rule.DeclAction"
	case modifierSetFields:
		return "rule.SetFieldsAction"
	case modifierWrapLiteral:
		return "rule.WrapLiteralAction"
	default:
		return "rule.DoDef"
	}
}

func decodeModifierPayload(m modifier, payload *yaml.Node, def *DoDef) error {
	switch m {
	case modifierInjectHooks:
		var a HookAction
		if err := payload.Decode(&a); err != nil {
			return ex.Wrap(err)
		}
		def.InjectHooks = &a
	case modifierInjectCode:
		var a CodeAction
		if err := payload.Decode(&a); err != nil {
			return ex.Wrap(err)
		}
		def.InjectCode = &a
	case modifierAddStructFields:
		var a StructAction
		if err := payload.Decode(&a); err != nil {
			return ex.Wrap(err)
		}
		def.AddStructFields = &a
	case modifierAddFile:
		var a FileAction
		if err := payload.Decode(&a); err != nil {
			return ex.Wrap(err)
		}
		def.AddFile = &a
	case modifierWrapCall:
		var a CallAction
		if err := payload.Decode(&a); err != nil {
			return ex.Wrap(err)
		}
		def.WrapCall = &a
	case modifierExpandDirective:
		var a DirectiveAction
		if err := payload.Decode(&a); err != nil {
			return ex.Wrap(err)
		}
		def.ExpandDirective = &a
	case modifierAssignValue:
		var a DeclAction
		if err := payload.Decode(&a); err != nil {
			return ex.Wrap(err)
		}
		def.AssignValue = &a
	case modifierSetFields:
		var a SetFieldsAction
		if err := payload.Decode(&a); err != nil {
			return ex.Wrap(err)
		}
		def.SetFields = &a
	case modifierWrapLiteral:
		var a WrapLiteralAction
		if err := payload.Decode(&a); err != nil {
			return ex.Wrap(err)
		}
		def.WrapLiteral = &a
	}
	return nil
}
