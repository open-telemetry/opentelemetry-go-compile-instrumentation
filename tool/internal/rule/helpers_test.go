// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package rule

import (
	"cmp"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

// splitFlatRule parses a flat rule YAML snippet into the base fields, where
// selector node, and typed action payload expected by the structured
// constructors. Production parsing only accepts the where/do shape (File.Rules);
// this lets existing per-rule constructor tests keep their fixtures while
// exercising the structured constructors directly.
func splitFlatRule[A any](yamlStr, name string, actionKeys ...string) (InstBaseRule, *yaml.Node, *A, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(yamlStr), &doc); err != nil {
		return InstBaseRule{}, nil, nil, err
	}
	if len(doc.Content) == 0 {
		return InstBaseRule{Name: name}, nil, new(A), nil
	}
	root := derefAlias(doc.Content[0])
	if root == nil || root.Kind != yaml.MappingNode {
		return InstBaseRule{}, nil, nil, yaml.Unmarshal([]byte(yamlStr), &struct{}{})
	}

	baseNode := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	actionNode := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	whereNode := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}

	for i := 0; i+1 < len(root.Content); i += 2 {
		k, v := root.Content[i], root.Content[i+1]
		switch {
		case k.Value == keyName || k.Value == selTarget || k.Value == selVersion || k.Value == keyImports:
			baseNode.Content = append(baseNode.Content, k, v)
		case slices.Contains(actionKeys, k.Value):
			actionNode.Content = append(actionNode.Content, k, v)
		default:
			whereNode.Content = append(whereNode.Content, k, v)
		}
	}

	var base InstBaseRule
	if len(baseNode.Content) > 0 {
		if err := baseNode.Decode(&base); err != nil {
			return InstBaseRule{}, nil, nil, err
		}
	}
	base.Name = cmp.Or(base.Name, name)

	var action A
	if len(actionNode.Content) > 0 {
		if err := actionNode.Decode(&action); err != nil {
			return InstBaseRule{}, nil, nil, err
		}
	}

	if len(whereNode.Content) == 0 {
		whereNode = nil
	}
	return base, whereNode, &action, nil
}

// splitFlatMap is like splitFlatRule for tests that assemble a flat map in Go.
func splitFlatMap[A any](
	t *testing.T,
	flat map[string]any,
	name string,
	actionKeys ...string,
) (InstBaseRule, *yaml.Node, *A) {
	t.Helper()
	data, err := yaml.Marshal(flat)
	require.NoError(t, err)
	base, where, action, err := splitFlatRule[A](string(data), name, actionKeys...)
	require.NoError(t, err)
	return base, where, action
}
