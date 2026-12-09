// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package rule

import (
	"bytes"
	"cmp"
	"errors"
	"io"
	"slices"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/util"
	"go.yaml.in/yaml/v3"
	"golang.org/x/mod/module"
	"golang.org/x/mod/semver"
)

const LegacyVersion = "v1.0.0"

// Entry is a named rule file entry that can be decoded by its consumer.
type Entry struct {
	Name string
	Node yaml.Node
}

// File is a parsed rule file with entries sorted by name.
type File struct {
	MinimumVersion string
	Legacy         bool
	Entries        []Entry
}

func ParseFile(data []byte) (File, error) {
	root, err := decodeSingleDocument(data)
	if err != nil {
		return File{}, err
	}
	if len(root.Content) == 0 {
		return File{MinimumVersion: LegacyVersion, Legacy: true}, nil
	}

	doc := root.Content[0]
	if doc.Kind != yaml.MappingNode {
		return File{}, ex.New("rule file root must be a mapping")
	}

	result := File{MinimumVersion: LegacyVersion, Legacy: true}
	seen := make(map[string]struct{})
	for i := 0; i < len(doc.Content); i += 2 {
		key := doc.Content[i]
		if key.Kind != yaml.ScalarNode || key.Tag != "!!str" {
			return File{}, ex.New("rule file mapping keys must be strings")
		}
		name := key.Value
		if _, ok := seen[name]; ok {
			return File{}, ex.Newf("mapping key %q already defined", name)
		}
		seen[name] = struct{}{}

		value := doc.Content[i+1]
		if name != "version" {
			result.Entries = append(result.Entries, Entry{Name: name, Node: *value})
			continue
		}

		if value.Kind != yaml.ScalarNode || value.Tag != "!!str" {
			return File{}, ex.New("minimum otelc version must be a string")
		}
		if !semver.IsValid(value.Value) || module.IsPseudoVersion(value.Value) {
			return File{}, ex.Newf("minimum otelc version %q is not a valid release version", value.Value)
		}
		result.MinimumVersion = value.Value
		result.Legacy = false
	}

	slices.SortFunc(result.Entries, func(a, b Entry) int {
		return cmp.Compare(a.Name, b.Name)
	})
	return result, nil
}

// Rules constructs the executable instrumentation rules in this file,
// dispatching each rule's type directly on its do modifier name.
func (f File) Rules() ([]InstRule, error) {
	rules := make([]InstRule, 0, len(f.Entries))
	for i := range f.Entries {
		built, err := parseRuleEntry(f.Entries[i].Name, &f.Entries[i].Node)
		if err != nil {
			return nil, err
		}
		rules = append(rules, built...)
	}
	return rules, nil
}

// parseRuleEntry parses a single named rule entry into one concrete rule per
// modifier in its do clause.
func parseRuleEntry(name string, body *yaml.Node) ([]InstRule, error) {
	body = derefAlias(body)
	if body == nil || body.Kind != yaml.MappingNode {
		return nil, ex.Newf("parsing rule %q: rule must be a mapping", name)
	}

	nodes, scanErr := scanRuleEntryKeys(name, body)
	if scanErr != nil {
		return nil, scanErr
	}
	whereNode, doNode := nodes.where, nodes.do

	var header struct {
		Name    string            `yaml:"name"`
		Target  Target            `yaml:"target"`
		Version string            `yaml:"version"`
		Imports map[string]string `yaml:"imports"`
	}
	if err := body.Decode(&header); err != nil {
		return nil, ex.Wrapf(err, "parsing rule %q", name)
	}

	if err := validateWhereKeys(whereNode); err != nil {
		return nil, ex.Wrapf(err, "rule %q", name)
	}

	if doNode == nil {
		return nil, ex.Newf("rule %q is missing do", name)
	}
	var do DoList
	if err := doNode.Decode(&do); err != nil {
		return nil, ex.Wrapf(err, "rule %q", name)
	}

	if header.Target.IsZero() {
		return nil, ex.Newf("rule %q has an empty target; target is required", name)
	}
	if err := header.Target.Validate(); err != nil {
		return nil, ex.Wrapf(err, "rule %q", name)
	}
	if err := util.ValidateVersionRange(header.Version); err != nil {
		return nil, ex.Wrapf(err, "rule %q", name)
	}

	filterWhere, err := whereFilter(whereNode)
	if err != nil {
		return nil, ex.Wrapf(err, "rule %q", name)
	}

	base := InstBaseRule{
		Name:    cmp.Or(header.Name, name),
		Target:  header.Target,
		Version: header.Version,
		Imports: header.Imports,
		Where:   filterWhere,
	}

	rules := make([]InstRule, 0, len(do))
	for i := range do {
		r, buildErr := buildRule(base, whereNode, &do[i])
		if buildErr != nil {
			return nil, buildErr
		}
		rules = append(rules, r)
	}
	return rules, nil
}

type ruleEntryNodes struct {
	where *yaml.Node
	do    *yaml.Node
}

// scanRuleEntryKeys validates top-level keys of a rule mapping and extracts its
// raw where and do child nodes.
func scanRuleEntryKeys(name string, body *yaml.Node) (ruleEntryNodes, error) {
	var nodes ruleEntryNodes
	var unknownKey string
	seen := make(map[string]struct{}, len(body.Content)/yamlPairStride)
	for i := 0; i+1 < len(body.Content); i += yamlPairStride {
		key := body.Content[i].Value
		if _, dup := seen[key]; dup {
			return ruleEntryNodes{}, ex.Newf("rule %q: mapping key %q already defined", name, key)
		}
		seen[key] = struct{}{}

		switch key {
		case orderField:
			return ruleEntryNodes{}, ex.Newf(
				"rule %q: order must be set on a do modifier, not at the top level of the rule",
				name,
			)
		case keyWhere:
			nodes.where = body.Content[i+1]
		case keyDo:
			nodes.do = body.Content[i+1]
		case keyName, selTarget, selVersion, keyImports:
		default:
			if unknownKey == "" {
				unknownKey = key
			}
		}
	}
	if unknownKey != "" {
		return ruleEntryNodes{}, ex.Newf("rule %q: unsupported top-level key %q", name, unknownKey)
	}
	return nodes, nil
}

// buildRule dispatches on the single modifier set in do and constructs the
// matching rule type from the shared base, the where selectors, and the typed
// modifier payload.
func buildRule(base InstBaseRule, where *yaml.Node, do *DoDef) (InstRule, error) {
	switch {
	case do.InjectHooks != nil:
		return NewInstFuncRule(base, where, do.InjectHooks)
	case do.InjectCode != nil:
		return NewInstRawRule(base, where, do.InjectCode)
	case do.WrapCall != nil:
		return NewInstCallRule(base, where, do.WrapCall)
	case do.AddStructFields != nil:
		return NewInstStructRule(base, where, do.AddStructFields)
	case do.AddFile != nil:
		return NewInstFileRule(base, do.AddFile)
	case do.ExpandDirective != nil:
		return NewInstDirectiveRule(base, where, do.ExpandDirective)
	case do.AssignValue != nil:
		return NewInstDeclRule(base, where, do.AssignValue)
	case do.SetFields != nil:
		return NewInstLitRule(base, where, do.SetFields)
	case do.WrapLiteral != nil:
		return NewInstWrapLiteralRule(base, where, do.WrapLiteral)
	default:
		// Unreachable: DoList.UnmarshalYAML enforces exactly one modifier per
		// entry before this dispatch runs.
		util.ShouldNotReachHere()
		return nil, ex.Newf("do entry names no known modifier")
	}
}

func CheckVersion(current, required string) error {
	if !semver.IsValid(current) || current == "v0.0.0" || module.IsPseudoVersion(current) {
		return nil
	}
	if semver.Compare(current, required) < 0 {
		return ex.Newf("requires otelc >= %s, current version is %s", required, current)
	}
	return nil
}

// decodeSingleDocument decodes data as one YAML document. yaml.Unmarshal reads
// only the first document of a stream, so a rule file split with "---" would
// silently lose every rule after the first separator, along with any syntax
// error in them.
func decodeSingleDocument(data []byte) (yaml.Node, error) {
	var root yaml.Node
	dec := yaml.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&root); err != nil && !errors.Is(err, io.EOF) {
		return yaml.Node{}, err
	}
	var extra yaml.Node
	switch err := dec.Decode(&extra); {
	case errors.Is(err, io.EOF):
		return root, nil
	case err != nil:
		return yaml.Node{}, err
	default:
		return yaml.Node{}, ex.Newf(
			"rule file contains a second YAML document starting at line %d; put all rules in one document",
			extra.Line)
	}
}
