// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package rule

import (
	"fmt"
	"slices"

	"go.yaml.in/yaml/v3"

	"go.opentelemetry.io/otelc/tool/ex"
)

// checkDuplicateMappingKeys rejects duplicate scalar keys inside a YAML mapping node.
func checkDuplicateMappingKeys(node *yaml.Node, scope string) error {
	resolved := resolveAlias(node)
	if resolved == nil || resolved.Kind != yaml.MappingNode {
		return nil
	}
	seen := make(map[string]struct{}, len(resolved.Content)/keyValuePairLen)
	for i := 0; i+1 < len(resolved.Content); i += keyValuePairLen {
		keyNode := resolved.Content[i]
		if isMergeKey(keyNode) {
			continue
		}
		key := keyNode.Value
		if _, dup := seen[key]; dup {
			if scope != "" {
				return ex.Newf("line %d: mapping key %q already defined in %s", keyNode.Line, key, scope)
			}
			return ex.Newf("line %d: mapping key %q already defined", keyNode.Line, key)
		}
		seen[key] = struct{}{}
	}
	return nil
}

// checkMappingKeys verifies that every key in a YAML mapping node is listed in
// allowed. Unknown keys fail fast with their YAML line number and a closest
// match suggestion when available.
func checkMappingKeys(node *yaml.Node, allowed []string, typeName string) error {
	resolved := resolveAlias(node)
	if resolved == nil || resolved.Kind != yaml.MappingNode {
		return nil
	}
	if err := checkDuplicateMappingKeys(resolved, ""); err != nil {
		return err
	}
	for _, entry := range mappingEntries(resolved) {
		key := entry.key.Value
		if slices.Contains(allowed, key) {
			continue
		}
		return formatUnknownFieldError(entry.key.Line, key, typeName, allowed)
	}
	return nil
}

// checkSequenceItemKeys validates every mapping item in a YAML sequence against
// allowed keys.
func checkSequenceItemKeys(seq *yaml.Node, allowed []string, typeName string) error {
	resolved := resolveAlias(seq)
	if resolved == nil || resolved.Kind != yaml.SequenceNode {
		return nil
	}
	for _, item := range resolved.Content {
		if err := checkMappingKeys(item, allowed, typeName); err != nil {
			return err
		}
	}
	return nil
}

// checkFilterDefKeys recursively validates keys inside a where.file FilterDef node.
func checkFilterDefKeys(node *yaml.Node) error {
	resolved := resolveAlias(node)
	if resolved == nil || resolved.Kind != yaml.MappingNode {
		return nil
	}
	allowed := allWhereFileKeys()
	if err := checkMappingKeys(resolved, allowed, "rule.FilterDef"); err != nil {
		return err
	}
	for _, entry := range mappingEntries(resolved) {
		switch entry.key.Value {
		case combAllOf, combOneOf:
			seq := resolveAlias(entry.val)
			if seq != nil && seq.Kind == yaml.SequenceNode {
				for _, child := range seq.Content {
					if err := checkFilterDefKeys(child); err != nil {
						return err
					}
				}
			}
		case combNot:
			if err := checkFilterDefKeys(entry.val); err != nil {
				return err
			}
		}
	}
	return nil
}

func formatUnknownFieldError(line int, field, typeName string, candidates []string) error {
	msg := fmt.Sprintf("field %s not found in type %s", field, typeName)
	if line > 0 {
		msg = fmt.Sprintf("line %d: %s", line, msg)
	}
	if suggestion := suggestName(field, candidates); suggestion != "" {
		msg = fmt.Sprintf("%s (did you mean %q?)", msg, suggestion)
	}
	return ex.New(msg)
}
