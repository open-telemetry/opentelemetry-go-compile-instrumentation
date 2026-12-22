// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package rule

import (
	"bytes"
	"errors"
	"io"
	"slices"
	"sort"
	"strconv"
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
	Path           string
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

	sort.Slice(result.Entries, func(i, j int) bool {
		return result.Entries[i].Name < result.Entries[j].Name
	})
	return result, nil
}

// Rules constructs the executable instrumentation rules in this file.
func (f File) Rules() ([]InstRule, error) {
	rules := make([]InstRule, 0)
	for _, entry := range f.Entries {
		entryRules, err := entry.rules()
		if err != nil {
			return nil, f.locateError(entry, err)
		}
		rules = append(rules, entryRules...)
	}
	return rules, nil
}

func (f File) locateError(entry Entry, err error) error {
	decodeErr, ok := errors.AsType[*decodeError](err)
	if !ok {
		if f.Path == "" {
			return err
		}
		return ex.Wrapf(err, "rule %q in %s", entry.Name, f.Path)
	}

	located := make([]string, len(decodeErr.messages))
	for i, msg := range decodeErr.messages {
		msg = decodeLinePattern.ReplaceAllString(msg, "")
		diag := Diagnostic{
			File:    f.Path,
			Line:    entry.Node.Line,
			Rule:    entry.Name,
			Message: annotateUnknownField(msg),
		}
		if m := unknownFieldPattern.FindStringSubmatch(msg); m != nil {
			pos := entry.locateField(m[2])
			diag.Line, diag.Column = pos.Line, pos.Column
		}
		located[i] = diag.String()
	}
	return ex.New(strings.Join(located, "\n"))
}

func (e Entry) locateField(field string) Diagnostic {
	node := resolveAlias(&e.Node)
	entries := mappingEntries(node)
	l := &fileLinter{}
	l.lintStructuredRule(e.Name, node, entries, indexEntries(entries))
	for _, d := range l.diags {
		if strings.Contains(d.Message, strconv.Quote(field)) {
			return d
		}
	}
	if key := findNestedKeyNode(node, field); key != nil {
		return Diagnostic{Line: key.Line, Column: key.Column}
	}
	return Diagnostic{Line: e.Node.Line}
}

func (e Entry) rules() ([]InstRule, error) {
	var fields map[string]any
	if err := e.Node.Decode(&fields); err != nil {
		return nil, wrapEntryLine(ex.Wrapf(err, "parsing rule"), e.Node.Line)
	}
	flatRules, err := Normalize(fields)
	if err != nil {
		return nil, wrapEntryLine(err, e.Node.Line)
	}
	rules := make([]InstRule, 0, len(flatRules))
	for _, flatFields := range flatRules {
		raw, marshalErr := yaml.Marshal(flatFields)
		if marshalErr != nil {
			return nil, wrapEntryLine(ex.Wrap(marshalErr), e.Node.Line)
		}
		r, ruleErr := newRule(raw, e.Name, flatFields)
		if ruleErr != nil {
			return nil, wrapEntryLine(ruleErr, e.Node.Line)
		}
		if r.GetTarget().IsZero() {
			return nil, wrapEntryLine(ex.New("rule has an empty target; target is required"), e.Node.Line)
		}
		if validateErr := r.GetTarget().Validate(); validateErr != nil {
			return nil, wrapEntryLine(validateErr, e.Node.Line)
		}
		if validateErr := util.ValidateVersionRange(r.GetVersion()); validateErr != nil {
			return nil, wrapEntryLine(validateErr, e.Node.Line)
		}
		if where := r.GetWhere(); r.IsRequired() && where != nil && usesIsTest(where.File) {
			return nil, wrapEntryLine(
				ex.Newf("required cannot be combined with where.file.is_test"), e.Node.Line)
		}
		rules = append(rules, r)
	}
	return rules, nil
}

// usesIsTest reports whether def sets is_test, on the node itself or inside a
// combinator. A required rule cannot use it: is_test excludes the rule from
// either every normal compile or every test compile, so a correct rule would
// fail setup under go build or go test.
func usesIsTest(def *FilterDef) bool {
	if def == nil {
		return false
	}
	nested := func(child FilterDef) bool { return usesIsTest(&child) }
	return def.IsTest != nil || usesIsTest(def.Not) ||
		slices.ContainsFunc(def.AllOf, nested) || slices.ContainsFunc(def.OneOf, nested)
}

func wrapEntryLine(err error, line int) error {
	if line <= 0 || strings.Contains(err.Error(), "line ") {
		return err
	}
	return ex.Wrapf(err, "line %d", line)
}

func newRule(raw []byte, name string, fields map[string]any) (InstRule, error) {
	switch {
	case fields[selStruct] != nil:
		return NewInstStructRule(raw, name)
	case fields[whereFile] != nil:
		return NewInstFileRule(raw, name)
	case fields[selDirective] != nil:
		return NewInstDirectiveRule(raw, name)
	case fields[rawField] != nil:
		return NewInstRawRule(raw, name)
	case fields[selFunc] != nil:
		return NewInstFuncRule(raw, name)
	case fields[selFunctionCall] != nil, fields[selMethodCall] != nil:
		return NewInstCallRule(raw, name)
	case fields[selStructLiteral] != nil:
		return NewInstLitRule(raw, name)
	case fields[selIdentifier] != nil:
		return NewInstDeclRule(raw, name)
	case fields[fieldNames] != nil:
		return NewInstVarRule(raw, name)
	default:
		return nil, ex.New("rule has no recognised selector")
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
