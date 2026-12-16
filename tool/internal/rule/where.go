// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package rule

import (
	"slices"

	"go.yaml.in/yaml/v3"

	"go.opentelemetry.io/otelc/tool/ex"
)

// validateAndExpandWhere validates a raw where YAML node against the schema.go
// selector registry and expands where.one-of into one mapping node per
// alternative. Without where.one-of it returns a single-element slice holding
// the original (possibly nil) node.
func validateAndExpandWhere(where *yaml.Node) ([]*yaml.Node, error) {
	if where == nil {
		return []*yaml.Node{nil}, nil
	}
	resolved := resolveAlias(where)
	if resolved.Kind != yaml.MappingNode {
		return nil, ex.Newf("where must be a map")
	}
	if err := checkDuplicateMappingKeys(resolved, keyWhere); err != nil {
		return nil, err
	}

	entries := mappingEntries(resolved)
	var oneOfNode *yaml.Node
	for _, entry := range entries {
		key := entry.key.Value
		if err := validateWhereEntry(key, entry.val); err != nil {
			return nil, err
		}
		if key == combOneOf {
			oneOfNode = entry.val
		}
	}

	if oneOfNode == nil {
		return []*yaml.Node{resolved}, nil
	}
	return expandWhereOneOf(resolved, entries, oneOfNode)
}

func validateWhereEntry(key string, val *yaml.Node) error {
	switch key {
	case selTarget:
		return ex.Newf("target must be top-level, not inside where")
	case selVersion:
		return ex.Newf("version must be top-level, not inside where")
	}
	if !isValidSelector(key) {
		if suggestion := suggestName(key, validWhereSelectorStrings()); suggestion != "" {
			return ex.Newf("unsupported where key %q (did you mean %q?)", key, suggestion)
		}
		return ex.Newf("unsupported where key %q", key)
	}
	switch key {
	case whereFile:
		fileNode := resolveAlias(val)
		if fileNode == nil || fileNode.Kind != yaml.MappingNode {
			return ex.Newf("where.file must be a map")
		}
		return checkFilterDefKeys(fileNode)
	case selSignature, selSignatureContains:
		return checkMappingKeys(val, signatureKeys(), "rule.FuncSignature")
	default:
		return nil
	}
}

// expandWhereOneOf returns one mapping node per where.one-of alternative. Each
// node holds the sibling selectors written next to one-of (for example recv or
// file) plus the single selector of that alternative. Only func and
// function_call may be used as alternatives.
func expandWhereOneOf(parent *yaml.Node, entries []yamlEntry, oneOfRaw *yaml.Node) ([]*yaml.Node, error) {
	oneOfSeq := resolveAlias(oneOfRaw)
	if oneOfSeq == nil || oneOfSeq.Kind != yaml.SequenceNode {
		return nil, ex.Newf("where.one-of must be a list")
	}
	if len(oneOfSeq.Content) == 0 {
		return nil, ex.Newf("where.one-of must not be empty")
	}

	siblings := make([]yamlEntry, 0, len(entries))
	for _, entry := range entries {
		key := entry.key.Value
		if key == combOneOf {
			continue
		}
		if key == selFunc || key == selFunctionCall {
			return nil, ex.Newf(
				"where.%s cannot be used together with where.one-of; add it as a one-of alternative",
				key,
			)
		}
		siblings = append(siblings, entry)
	}

	expanded := make([]*yaml.Node, 0, len(oneOfSeq.Content))
	for i, itemRaw := range oneOfSeq.Content {
		item := resolveAlias(itemRaw)
		if item == nil || item.Kind != yaml.MappingNode {
			return nil, ex.Newf("where.one-of[%d] must be a map", i)
		}
		if err := checkDuplicateMappingKeys(item, "where.one-of"); err != nil {
			return nil, err
		}
		itemEntries := mappingEntries(item)
		if len(itemEntries) != 1 {
			return nil, ex.Newf("where.one-of[%d] must set exactly one selector", i)
		}
		alt := itemEntries[0]
		switch alt.key.Value {
		case selFunc, selFunctionCall:
		default:
			return nil, ex.Newf(
				"where.one-of[%d]: selector %q is not supported; use %q or %q",
				i, alt.key.Value, selFunc, selFunctionCall,
			)
		}

		content := make([]*yaml.Node, 0, (len(siblings)+1)*keyValuePairLen)
		for _, sib := range siblings {
			content = append(content, sib.key, sib.val)
		}
		content = append(content, alt.key, alt.val)
		expanded = append(expanded, &yaml.Node{
			Kind:    yaml.MappingNode,
			Tag:     "!!map",
			Line:    parent.Line,
			Column:  parent.Column,
			Content: content,
		})
	}
	return expanded, nil
}

// decodeWhereSelectors decodes point selectors from a validated where YAML node
// into a rule-specific selector struct and rejects point selectors that are
// incompatible with the modifier m.
func decodeWhereSelectors(where *yaml.Node, m modifier, dst any) error {
	if where == nil {
		return nil
	}
	if err := checkWhereAllowedForModifier(where, m); err != nil {
		return err
	}
	if err := where.Decode(dst); err != nil {
		return ex.Wrap(err)
	}
	return nil
}

func checkWhereAllowedForModifier(where *yaml.Node, m modifier) error {
	spec, ok := lookupModifierSchema(m)
	if !ok {
		return nil
	}
	for _, entry := range mappingEntries(where) {
		key := entry.key.Value
		switch key {
		case whereFile, combAllOf, combOneOf, combNot:
			continue
		}
		if !slices.Contains(spec.allowedWhere, key) {
			return formatUnknownFieldError(entry.key.Line, key, "rule.WhereDef", spec.allowedWhere)
		}
	}
	return nil
}

// populateWhereFilter decodes the file-filter and qualifier subset of a where
// YAML node onto base.Where when any filter or qualifier keys are present.
func populateWhereFilter(base *InstBaseRule, where *yaml.Node) error {
	if where == nil {
		return nil
	}
	var raw struct {
		File  *FilterDef `yaml:"file"`
		AllOf []WhereDef `yaml:"all-of"`
		OneOf []WhereDef `yaml:"one-of"`
		Not   *WhereDef  `yaml:"not"`
	}
	if err := where.Decode(&raw); err != nil {
		return ex.Wrap(err)
	}
	if raw.File == nil && len(raw.AllOf) == 0 && len(raw.OneOf) == 0 && raw.Not == nil {
		return nil
	}
	base.Where = &WhereDef{
		File:  raw.File,
		AllOf: raw.AllOf,
		OneOf: raw.OneOf,
		Not:   raw.Not,
	}
	return nil
}
