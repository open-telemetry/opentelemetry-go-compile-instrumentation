// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package rule

import (
	"bytes"
	"errors"
	"io"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"
	"golang.org/x/mod/module"
	"golang.org/x/mod/semver"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/util"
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
	for i := 0; i < len(doc.Content); i += keyValuePairLen {
		key := doc.Content[i]
		if key.Kind != yaml.ScalarNode || key.Tag != yamlTagStr {
			return File{}, ex.New("rule file mapping keys must be strings")
		}
		name := key.Value
		if _, ok := seen[name]; ok {
			return File{}, ex.Newf("mapping key %q already defined", name)
		}
		seen[name] = struct{}{}

		value := doc.Content[i+1]
		if name != keyVersion {
			result.Entries = append(result.Entries, Entry{Name: name, Node: *value})
			continue
		}

		if value.Kind != yaml.ScalarNode || value.Tag != yamlTagStr {
			return File{}, ex.New("minimum otelc version must be a string")
		}
		if !semver.IsValid(value.Value) || module.IsPseudoVersion(value.Value) {
			return File{}, ex.Newf("minimum otelc version %q is not a valid release version", value.Value)
		}
		result.MinimumVersion = value.Value
		result.Legacy = false
	}

	sort.Slice(result.Entries, func(i, j int) bool {
		return result.Entries[i].Name < result.Entries[j].Name
	})
	return result, nil
}

// Rules constructs the executable instrumentation rules in this file,
// dispatching each rule directly on its do modifier name.
func (f File) Rules() ([]InstRule, error) {
	rules := make([]InstRule, 0, len(f.Entries))
	for _, entry := range f.Entries {
		entryRules, err := entry.rules()
		if err != nil {
			return nil, err
		}
		rules = append(rules, entryRules...)
	}
	return rules, nil
}

func (e Entry) rules() ([]InstRule, error) {
	rules, err := parseRuleEntry(e.Name, &e.Node)
	if err != nil {
		return nil, wrapEntryLine(err, e.Node.Line)
	}
	return rules, nil
}

type ruleEntryNodes struct {
	where *yaml.Node
	do    *yaml.Node
}

// parseRuleEntry parses a single named rule entry directly from its YAML AST,
// expanding where.one-of alternatives and dispatching each do modifier on its
// modifier name to the matching rule constructor.
func parseRuleEntry(name string, body *yaml.Node) ([]InstRule, error) {
	body = resolveAlias(body)
	if body == nil || body.Kind != yaml.MappingNode {
		return nil, ex.Newf("parsing rule %q: rule must be a mapping", name)
	}

	nodes, scanErr := scanRuleEntryKeys(name, body)
	if scanErr != nil {
		return nil, scanErr
	}

	var header struct {
		Name    string            `yaml:"name"`
		Target  Target            `yaml:"target"`
		Version string            `yaml:"version"`
		Imports map[string]string `yaml:"imports"`
	}
	if err := body.Decode(&header); err != nil {
		return nil, ex.Wrapf(err, "parsing rule %q", name)
	}

	whereNodes, whereErr := validateAndExpandWhere(nodes.where)
	if whereErr != nil {
		return nil, ex.Wrapf(whereErr, "rule %q", name)
	}

	if nodes.do == nil {
		return nil, ex.Newf("rule %q is missing do", name)
	}
	var do DoList
	if err := nodes.do.Decode(&do); err != nil {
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

	ruleName := header.Name
	if ruleName == "" {
		ruleName = name
	}

	rules := make([]InstRule, 0, len(whereNodes)*len(do))
	for _, w := range whereNodes {
		base := InstBaseRule{
			Name:    ruleName,
			Target:  header.Target,
			Version: header.Version,
			Imports: header.Imports,
		}
		if filterErr := populateWhereFilter(&base, w); filterErr != nil {
			return nil, ex.Wrapf(filterErr, "rule %q", name)
		}
		for i := range do {
			r, buildErr := buildRule(base, w, &do[i])
			if buildErr != nil {
				return nil, buildErr
			}
			rules = append(rules, r)
		}
	}
	return rules, nil
}

// scanRuleEntryKeys validates top-level keys of a rule mapping and extracts its
// raw where and do child nodes.
func scanRuleEntryKeys(name string, body *yaml.Node) (ruleEntryNodes, error) {
	if err := checkDuplicateMappingKeys(body, ""); err != nil {
		return ruleEntryNodes{}, ex.Wrapf(err, "rule %q", name)
	}

	var nodes ruleEntryNodes
	var unknownNode *yaml.Node
	for _, entry := range mappingEntries(body) {
		key := entry.key.Value
		switch key {
		case orderField:
			return ruleEntryNodes{}, ex.Newf(
				"rule %q: order must be set on a do modifier, not at the top level of the rule",
				name,
			)
		case keyWhere:
			nodes.where = entry.val
		case keyDo:
			nodes.do = entry.val
		case keyName, keyTarget, keyVersion, keyImports:
		default:
			if unknownNode == nil {
				unknownNode = entry.key
			}
		}
	}
	if unknownNode != nil {
		if suggestion := suggestName(unknownNode.Value, allTopLevelKeys()); suggestion != "" {
			return ruleEntryNodes{}, ex.Newf(
				"rule %q: unsupported top-level key %q (did you mean %q?)",
				name, unknownNode.Value, suggestion,
			)
		}
		return ruleEntryNodes{}, ex.Newf("rule %q: unsupported top-level key %q", name, unknownNode.Value)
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
		return NewInstFileRule(base, where, do.AddFile)
	case do.ExpandDirective != nil:
		return NewInstDirectiveRule(base, where, do.ExpandDirective)
	case do.AssignValue != nil:
		return NewInstDeclRule(base, where, do.AssignValue)
	case do.SetFields != nil:
		return NewInstLitRule(base, where, do.SetFields)
	case do.WrapLiteral != nil:
		return NewInstWrapLiteralRule(base, where, do.WrapLiteral)
	default:
		return nil, ex.Newf("rule %q has no recognised do modifier", base.Name)
	}
}

func wrapEntryLine(err error, line int) error {
	if line <= 0 || strings.Contains(err.Error(), "line ") {
		return err
	}
	return ex.Wrapf(err, "line %d", line)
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
