// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package rule

import (
	"go.opentelemetry.io/otelc/tool/ex"
	"go.yaml.in/yaml/v3"
)

// yamlPairStride is the number of Content entries per key/value pair in a
// yaml.MappingNode.
const yamlPairStride = 2

func derefAlias(n *yaml.Node) *yaml.Node {
	for n != nil && n.Kind == yaml.AliasNode {
		n = n.Alias
	}
	return n
}

// validateWhereKeys rejects package selectors nested inside where, non-map
// where/where.file nodes, and unrecognized where keys, so malformed or typo'd
// selectors fail loudly at load time instead of being silently ignored.
func validateWhereKeys(where *yaml.Node) error {
	if where == nil {
		return nil
	}
	where = derefAlias(where)
	if where == nil || where.Kind != yaml.MappingNode {
		return ex.Newf("where must be a map")
	}
	seen := make(map[string]struct{}, len(where.Content)/yamlPairStride)
	for i := 0; i+1 < len(where.Content); i += yamlPairStride {
		key := where.Content[i].Value
		if _, dup := seen[key]; dup {
			return ex.Newf("mapping key %q already defined in where", key)
		}
		seen[key] = struct{}{}

		switch key {
		case selTarget:
			return ex.Newf("target must be top-level, not inside where")
		case selVersion:
			return ex.Newf("version must be top-level, not inside where")
		case whereFile:
			fileNode := derefAlias(where.Content[i+1])
			if fileNode == nil || fileNode.Kind != yaml.MappingNode {
				return ex.Newf("where.file must be a map")
			}
		default:
			if !isValidSelector(key) {
				return ex.Newf("unsupported where key %q", key)
			}
		}
	}
	return nil
}

// decodeWhereSelectors decodes a where clause's point and narrowing selectors
// onto a concrete rule struct. File predicates and combinators have no matching
// fields on concrete rule structs and are routed to base.Where by whereFilter.
func decodeWhereSelectors(where *yaml.Node, target any) error {
	if where == nil {
		return nil
	}
	if err := where.Decode(target); err != nil {
		return ex.Wrap(err)
	}
	return nil
}

// whereFilter extracts only the file-predicate portion of a where clause (the
// file leaf plus all-of/one-of/not combinators) consumed by the setup Filter.
// Point selectors are decoded onto concrete rule structs instead and must not
// leak into the returned WhereDef. Returns nil when no file predicate or
// combinator is set.
//
//nolint:nilnil // a nil WhereDef means "no executable where predicate"
func whereFilter(where *yaml.Node) (*WhereDef, error) {
	if where == nil {
		return nil, nil
	}
	var w WhereDef
	if err := where.Decode(&w); err != nil {
		return nil, ex.Wrap(err)
	}
	if w.File == nil && w.AllOf == nil && w.OneOf == nil && w.Not == nil {
		return nil, nil
	}
	return &WhereDef{File: w.File, AllOf: w.AllOf, OneOf: w.OneOf, Not: w.Not}, nil
}
