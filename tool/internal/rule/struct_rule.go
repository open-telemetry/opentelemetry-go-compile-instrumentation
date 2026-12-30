// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package rule

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/token"
	"maps"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"go.opentelemetry.io/otelc/tool/ex"
)

// InstStructField represents a single field to be added to a struct.
//
// When Accessors is set, otelc also adds a getter and a setter for the field
// to the target package and exports them with //go:linkname, so a hook
// package that compiles against the uninstrumented package can still read
// and write the field. See StructFieldGetterName and StructFieldSetterName.
type InstStructField struct {
	Name      string `json:"name"                yaml:"name"`
	Type      string `json:"type"                yaml:"type"`
	Accessors bool   `json:"accessors,omitempty" yaml:"accessors,omitempty"`
}

// StructFieldGetterName returns the name of the getter otelc adds for an
// accessor field. See docs/rules.md and util.LinknameSymbolPrefix for the
// symbol hooks link to.
func StructFieldGetterName(structName, field string) string {
	return "otelcGet_" + structName + "_" + field
}

// StructFieldSetterName returns the name of the setter otelc adds for an
// accessor field. See docs/rules.md and util.LinknameSymbolPrefix for the
// symbol hooks link to.
func StructFieldSetterName(structName, field string) string {
	return "otelcSet_" + structName + "_" + field
}

// StructSelector selects one or more struct type declarations in a target
// package. It is written either as a single exact struct name (string), or as
// a filter object with exported and/or implements predicates:
//
//	struct: Conn
//
//	struct:
//	  exported: true
//	  implements: io.Closer
type StructSelector struct {
	Name       string
	Exported   *bool
	Implements string
}

type structFilterPayload struct {
	Exported   *bool  `json:"exported,omitempty"   yaml:"exported,omitempty"`
	Implements string `json:"implements,omitempty" yaml:"implements,omitempty"`
}

// NewStructSelector returns a StructSelector that matches a single struct by
// exact name.
func NewStructSelector(name string) StructSelector {
	return StructSelector{Name: name}
}

// IsZero reports whether s has neither an exact name nor any filter predicate.
func (s *StructSelector) IsZero() bool {
	return strings.TrimSpace(s.Name) == "" && s.Exported == nil && strings.TrimSpace(s.Implements) == ""
}

// IsPattern reports whether s selects structs by filter predicate(s) rather
// than by exact name.
func (s *StructSelector) IsPattern() bool {
	return s.Exported != nil || strings.TrimSpace(s.Implements) != ""
}

// HasImplements reports whether s constrains matched structs to implement an
// interface.
func (s *StructSelector) HasImplements() bool {
	return strings.TrimSpace(s.Implements) != ""
}

// String renders s for logs and error messages.
func (s *StructSelector) String() string {
	if !s.IsPattern() {
		return s.Name
	}
	parts := make([]string, 0, len(structSelectorKeys()))
	if s.Exported != nil {
		parts = append(parts, fmt.Sprintf("%s=%t", structKeyExported, *s.Exported))
	}
	if s.Implements != "" {
		parts = append(parts, fmt.Sprintf("%s=%s", structKeyImplements, s.Implements))
	}
	return "{" + strings.Join(parts, ", ") + "}"
}

func isValidInterfaceName(s string) bool {
	typeName := s
	if lastDot := strings.LastIndexByte(s, '.'); lastDot >= 0 {
		pkgPath := s[:lastDot]
		if !isValidInterfacePkgPath(pkgPath) {
			return false
		}
		typeName = s[lastDot+1:]
	}
	return token.IsIdentifier(typeName) && typeName != "_" && token.Lookup(typeName) == token.IDENT
}

func isValidInterfacePkgPath(pkgPath string) bool {
	if pkgPath == "" {
		return false
	}
	for seg := range strings.SplitSeq(pkgPath, "/") {
		if seg == "" || strings.HasPrefix(seg, ".") || strings.HasSuffix(seg, ".") || strings.Contains(seg, "..") {
			return false
		}
		for i := range len(seg) {
			if !isImportPathByte(seg[i]) {
				return false
			}
		}
	}
	return true
}

func isImportPathByte(b byte) bool {
	return (b >= 'A' && b <= 'Z') ||
		(b >= 'a' && b <= 'z') ||
		(b >= '0' && b <= '9') ||
		b == '_' || b == '.' || b == '-' || b == '+' || b == '~'
}

// Validate rejects an empty, conflicting, or malformed struct selector.
func (s *StructSelector) Validate() error {
	hasName := strings.TrimSpace(s.Name) != ""
	if hasName && s.IsPattern() {
		return ex.New("struct cannot set both an exact name and filter fields")
	}
	if !hasName && !s.IsPattern() {
		return ex.New("struct cannot be empty")
	}
	if impl := strings.TrimSpace(s.Implements); impl != "" && !isValidInterfaceName(impl) {
		return ex.Newf("struct.%s must name an interface type as [pkg.]Name, got %q", structKeyImplements, s.Implements)
	}
	return nil
}

// UnmarshalYAML accepts either an exact struct name string or a filter mapping.
func (s *StructSelector) UnmarshalYAML(node *yaml.Node) error {
	*s = StructSelector{}
	node = resolveAlias(node)
	switch node.Kind {
	case yaml.ScalarNode:
		if node.Tag == yamlNullTag {
			return nil
		}
		if node.Tag != yamlTagStr {
			return ex.New("struct must be a string or a filter map")
		}
		s.Name = node.Value
		return nil
	case yaml.MappingNode:
		return s.unmarshalYAMLFilter(node)
	case yaml.DocumentNode, yaml.SequenceNode, yaml.AliasNode:
		return ex.New("struct must be a string or a filter map")
	}
	return ex.New("struct must be a string or a filter map")
}

func (s *StructSelector) unmarshalYAMLFilter(node *yaml.Node) error {
	entries := mappingEntries(node)
	if len(entries) == 0 {
		return ex.Newf("struct filter must specify at least one of %s or %s", structKeyExported, structKeyImplements)
	}
	seen := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		k, v := entry.key, resolveAlias(entry.val)
		if k.Kind != yaml.ScalarNode || k.Tag != yamlTagStr {
			return ex.New("struct filter keys must be strings")
		}
		if _, dup := seen[k.Value]; dup {
			return ex.Newf("duplicate key %q in struct filter", k.Value)
		}
		seen[k.Value] = struct{}{}
		if err := s.decodeYAMLFilterField(k.Value, v); err != nil {
			return err
		}
	}
	return nil
}

func (s *StructSelector) decodeYAMLFilterField(key string, val *yaml.Node) error {
	switch key {
	case structKeyExported:
		if val.Kind != yaml.ScalarNode || val.Tag != yamlTagBool {
			return ex.Newf("struct.%s must be a boolean", structKeyExported)
		}
		var b bool
		if err := val.Decode(&b); err != nil {
			return ex.Wrapf(err, "struct.%s must be a boolean", structKeyExported)
		}
		s.Exported = &b
		return nil
	case structKeyImplements:
		if val.Kind != yaml.ScalarNode || val.Tag != yamlTagStr {
			return ex.Newf("struct.%s must be a string", structKeyImplements)
		}
		if strings.TrimSpace(val.Value) == "" {
			return ex.Newf("struct.%s cannot be empty", structKeyImplements)
		}
		s.Implements = strings.TrimSpace(val.Value)
		return nil
	default:
		if suggestion := suggestName(key, structSelectorKeys()); suggestion != "" {
			return ex.Newf("unknown field %q in struct filter (did you mean %q?)", key, suggestion)
		}
		return ex.Newf("unknown field %q in struct filter", key)
	}
}

// MarshalYAML writes s back in the shape UnmarshalYAML reads.
func (s StructSelector) MarshalYAML() (any, error) {
	if !s.IsPattern() {
		return s.Name, nil
	}
	return structFilterPayload{Exported: s.Exported, Implements: s.Implements}, nil
}

// UnmarshalJSON accepts either an exact struct name string or a filter object.
func (s *StructSelector) UnmarshalJSON(data []byte) error {
	*s = StructSelector{}
	trimmed := bytes.TrimSpace(data)
	if bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	var single string
	if err := json.Unmarshal(trimmed, &single); err == nil {
		s.Name = single
		return nil
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &raw); err != nil {
		return ex.Wrapf(err, "struct must be a string or a filter object")
	}
	if len(raw) == 0 {
		return ex.Newf("struct filter must specify at least one of %s or %s", structKeyExported, structKeyImplements)
	}
	for _, k := range slices.Sorted(maps.Keys(raw)) {
		if err := s.decodeJSONFilterField(k, bytes.TrimSpace(raw[k])); err != nil {
			return err
		}
	}
	return nil
}

func (s *StructSelector) decodeJSONFilterField(key string, val []byte) error {
	switch key {
	case structKeyExported:
		if bytes.Equal(val, []byte("null")) {
			return ex.Newf("struct.%s must be a boolean", structKeyExported)
		}
		var b bool
		if err := json.Unmarshal(val, &b); err != nil {
			return ex.Newf("struct.%s must be a boolean", structKeyExported)
		}
		s.Exported = &b
		return nil
	case structKeyImplements:
		if bytes.Equal(val, []byte("null")) {
			return ex.Newf("struct.%s must be a string", structKeyImplements)
		}
		var iface string
		if err := json.Unmarshal(val, &iface); err != nil {
			return ex.Newf("struct.%s must be a string", structKeyImplements)
		}
		if strings.TrimSpace(iface) == "" {
			return ex.Newf("struct.%s cannot be empty", structKeyImplements)
		}
		s.Implements = strings.TrimSpace(iface)
		return nil
	default:
		if suggestion := suggestName(key, structSelectorKeys()); suggestion != "" {
			return ex.Newf("unknown field %q in struct filter (did you mean %q?)", key, suggestion)
		}
		return ex.Newf("unknown field %q in struct filter", key)
	}
}

// MarshalJSON writes s back in the shape UnmarshalJSON reads.
func (s StructSelector) MarshalJSON() ([]byte, error) {
	if !s.IsPattern() {
		return json.Marshal(s.Name)
	}
	return json.Marshal(structFilterPayload{Exported: s.Exported, Implements: s.Implements})
}

// InstStructRule represents a rule that adds new fields to one or more target
// structs. For example, to inject a custom field into a struct:
//
//	add_new_field:
//	  target: main
//	  struct: MyStruct
//	  new_field:
//	    - name: NewField
//	      type: string
type InstStructRule struct {
	InstBaseRule `yaml:",inline"`

	Struct   StructSelector     `json:"struct"    yaml:"struct"`
	NewField []*InstStructField `json:"new_field" yaml:"new_field"`
}

// NewInstStructRule loads and validates an InstStructRule from YAML data.
func NewInstStructRule(data []byte, name string) (*InstStructRule, error) {
	var r InstStructRule
	if err := decodeRuleYAML(data, &r); err != nil {
		return nil, err
	}
	if r.Name == "" {
		r.Name = name
	}
	if err := r.validate(); err != nil {
		return nil, ex.Wrapf(err, "invalid struct rule")
	}
	return &r, nil
}

// HasImplementsFilter reports whether r constrains matched structs by interface
// implementation.
func (r *InstStructRule) HasImplementsFilter() bool {
	return r.Struct.HasImplements()
}

func (r *InstStructRule) validate() error {
	if r.IsRequired() && r.HasImplementsFilter() {
		return ex.Newf("required cannot be combined with struct.implements selector")
	}
	if err := r.Struct.Validate(); err != nil {
		return err
	}
	seen := make(map[string]bool, len(r.NewField))
	for i, f := range r.NewField {
		if f == nil {
			return ex.Newf("new_field[%d] cannot be empty", i)
		}
		if strings.TrimSpace(f.Name) == "" {
			return ex.Newf("new_field[%d].name cannot be empty", i)
		}
		if !token.IsIdentifier(f.Name) {
			return ex.Newf("new_field[%d].name %q is not a valid Go identifier", i, f.Name)
		}
		if strings.TrimSpace(f.Type) == "" {
			return ex.Newf("new_field[%d].type cannot be empty", i)
		}
		if f.Accessors && f.Name == "_" {
			return ex.Newf("new_field[%d] cannot have accessors: a blank field cannot be read or written", i)
		}
		// Go allows a struct to declare the blank identifier as a field name
		// any number of times (e.g. padding fields), so "_" is exempt here.
		if f.Name != "_" {
			if seen[f.Name] {
				return ex.Newf("new_field %q is declared more than once", f.Name)
			}
			seen[f.Name] = true
		}
	}
	return nil
}
