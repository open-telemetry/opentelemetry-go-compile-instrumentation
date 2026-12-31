// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package rule

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

func TestParse(t *testing.T) {
	tests := []struct {
		name        string
		content     string
		wantVersion string
		wantLegacy  bool
		wantRules   []string
		wantErr     string
	}{
		{
			name: "versioned",
			content: `version: "v1.1.0"
rule:
  target: example.com/pkg
  version: v2.0.0,v3.0.0
`,
			wantVersion: "v1.1.0",
			wantRules:   []string{"rule"},
		},
		{
			name: "legacy",
			content: `rule:
  target: example.com/pkg
`,
			wantVersion: LegacyVersion,
			wantLegacy:  true,
			wantRules:   []string{"rule"},
		},
		{
			name: "sorted entries",
			content: `zebra:
  target: example.com/zebra
alpha:
  target: example.com/alpha
`,
			wantVersion: LegacyVersion,
			wantLegacy:  true,
			wantRules:   []string{"alpha", "zebra"},
		},
		{name: "empty", wantVersion: LegacyVersion, wantLegacy: true},
		{name: "invalid yaml", content: "rule: {", wantErr: "did not find expected node content"},
		{name: "second document", content: "a: {}\n---\nb: {}\n", wantErr: "second YAML document starting at line 2"},
		{name: "invalid second document", content: "a: {}\n---\nb: [x\n", wantErr: "did not find expected"},
		{
			name:        "explicit document markers",
			content:     "---\na: {}\n...\n",
			wantVersion: LegacyVersion,
			wantLegacy:  true,
			wantRules:   []string{"a"},
		},
		{name: "non mapping root", content: "- rule", wantErr: "root must be a mapping"},
		{name: "numeric key", content: "1: {}", wantErr: "mapping keys must be strings"},
		{name: "complex key", content: "? [rule]\n: {}", wantErr: "mapping keys must be strings"},
		{name: "missing v prefix", content: `version: "1.0.0"`, wantErr: "not a valid release version"},
		{name: "empty version", content: `version: ""`, wantErr: "not a valid release version"},
		{name: "numeric version", content: `version: 1`, wantErr: "must be a string"},
		{name: "mapping version", content: "version:\n  major: 1", wantErr: "must be a string"},
		{
			name: "duplicate rule",
			content: `rule:
  target: example.com/first
rule:
  target: example.com/second
`,
			wantErr: `mapping key "rule" already defined`,
		},
		{
			name: "duplicate version",
			content: `version: "v1.0.0"
version: "v1.1.0"
`,
			wantErr: `mapping key "version" already defined`,
		},
		{
			name:    "pseudo version",
			content: `version: "v1.1.1-0.20260827000000-abcdefabcdef"`,
			wantErr: "not a valid release version",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			doc, err := ParseFile([]byte(test.content))
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.wantVersion, doc.MinimumVersion)
			assert.Equal(t, test.wantLegacy, doc.Legacy)
			assert.Equal(t, test.wantRules, entryNames(doc.Entries))
		})
	}
}

func TestParseLegacyFilePreservesRules(t *testing.T) {
	// An unversioned file is the legacy baseline: it parses to LegacyVersion
	// and its entries are returned unchanged.
	doc, err := ParseFile([]byte(`server_hook:
  target: net/http
  where:
    func: ServeHTTP
    recv: serverHandler
  do:
    - inject_hooks:
        before: BeforeServeHTTP
        after: AfterServeHTTP
        path: example.com/hooks
`))
	require.NoError(t, err)
	assert.Equal(t, LegacyVersion, doc.MinimumVersion)
	assert.True(t, doc.Legacy)

	rules, err := doc.Rules()
	require.NoError(t, err)
	require.Len(t, rules, 1)
	assert.Equal(t, "server_hook", rules[0].GetName())
	assert.Equal(t, "net/http", rules[0].GetTarget().String())
}

func TestFileRules(t *testing.T) {
	tests := []struct {
		name     string
		content  string
		wantType any
		wantErr  string
	}{
		{
			name:     "struct",
			content:  "rule:\n  target: example.com/pkg\n  struct: Server\n",
			wantType: &InstStructRule{},
		},
		{
			name:     "file",
			content:  "rule:\n  target: example.com/pkg\n  file: hook.go\n  path: example.com/hooks\n",
			wantType: &InstFileRule{},
		},
		{
			name:     "directive",
			content:  "rule:\n  target: example.com/pkg\n  directive: otelc:span\n  template: _ = 0\n",
			wantType: &InstDirectiveRule{},
		},
		{
			name:     "raw",
			content:  "rule:\n  target: example.com/pkg\n  func: Run\n  raw: _ = 0\n",
			wantType: &InstRawRule{},
		},
		{
			name:     "function",
			content:  "rule:\n  target: example.com/pkg\n  func: Run\n  before: BeforeRun\n  path: example.com/hooks\n",
			wantType: &InstFuncRule{},
		},
		{
			name:     "function call",
			content:  "rule:\n  target: example.com/pkg\n  function_call: net/http.Get\n  replace: tracedGet({{ . }})\n",
			wantType: &InstCallRule{},
		},
		{
			name:     "method call",
			content:  "rule:\n  target: example.com/pkg\n  method_call: go.uber.org/zap.Logger.Info\n  replace: tracedInfo({{ . }})\n",
			wantType: &InstCallRule{},
		},
		{
			name:     "struct literal",
			content:  "rule:\n  target: example.com/pkg\n  struct_literal: example.com/pkg.Client\n  field:\n    - name: Transport\n      value: tracedTransport\n",
			wantType: &InstLitRule{},
		},
		{
			name:     "identifier",
			content:  "rule:\n  target: example.com/pkg\n  identifier: DefaultClient\n  replace: tracedClient\n",
			wantType: &InstDeclRule{},
		},
		{
			name:    "normalize error",
			content: "rule:\n  target: example.com/pkg\n  where:\n    target: other.example/pkg\n  do:\n    inject_code:\n      raw: _ = 0\n",
			wantErr: "target must be top-level",
		},
		{
			name:    "constructor error",
			content: "rule:\n  target: example.com/pkg\n  directive: ''\n",
			wantErr: "directive",
		},
		{
			name:    "unrecognized selector",
			content: "rule:\n  target: example.com/pkg\n",
			wantErr: "no recognised selector",
		},
		{
			name:     "inject_code without func selects by signature",
			content:  "rule:\n  target: example.com/pkg\n  where:\n    kind: func_literal\n    last_result: error\n  do:\n    - inject_code:\n        raw: _ = 0\n",
			wantType: &InstRawRule{},
		},
		{
			name:    "inject_hooks with kind func_literal",
			content: "rule:\n  target: example.com/pkg\n  where:\n    func: Run\n    kind: func_literal\n  do:\n    - inject_hooks:\n        before: Before\n        path: example.com/hooks\n",
			wantErr: "field kind not found",
		},
		{
			name:    "inject_hooks with kind var",
			content: "rule:\n  target: example.com/pkg\n  where:\n    func: Run\n    kind: var\n  do:\n    - inject_hooks:\n        before: Before\n        path: example.com/hooks\n",
			wantErr: "field kind not found",
		},
		{
			name:    "inject_code without func",
			content: "rule:\n  target: example.com/pkg\n  do:\n    - inject_code:\n        raw: _ = 0\n",
			wantErr: "func cannot be empty",
		},
		{
			name:    "empty target",
			content: "rule:\n  target: '  '\n  func: Run\n  raw: _ = 0\n",
			wantErr: "empty target",
		},
		{
			name:    "invalid glob",
			content: "rule:\n  target: example.com/[pkg\n  func: Run\n  raw: _ = 0\n",
			wantErr: "not a valid glob pattern",
		},
		{
			name:     "struct with target list",
			content:  "rule:\n  target:\n    - example.com/pkg\n    - not: example.com/pkg/internal\n  struct: Server\n",
			wantType: &InstStructRule{},
		},
		{
			name:     "function call with target list",
			content:  "rule:\n  target: [$root, main]\n  function_call: net/http.Get\n  replace: tracedGet({{ . }})\n",
			wantType: &InstCallRule{},
		},
		{
			name: "structured rule with target list",
			content: "rule:\n  target:\n    - example.com/pkg/**\n    - not: example.com/pkg/mock\n" +
				"  where:\n    func: Run\n  do:\n    - inject_code:\n        raw: _ = 0\n",
			wantType: &InstRawRule{},
		},
		{
			name:    "target list with only not entries",
			content: "rule:\n  target:\n    - not: example.com/pkg\n  func: Run\n  raw: _ = 0\n",
			wantErr: "selects no package",
		},
		{
			name:    "target list with an invalid entry",
			content: "rule:\n  target:\n    - skip: example.com/pkg\n  func: Run\n  raw: _ = 0\n",
			wantErr: "must be a pattern or {not: pattern}",
		},
		{
			name:    "target list with an invalid glob",
			content: "rule:\n  target:\n    - example.com/pkg\n    - not: example.com/[pkg\n  func: Run\n  raw: _ = 0\n",
			wantErr: "not a valid glob pattern",
		},
		{
			name:    "invalid version range",
			content: "rule:\n  target: example.com/pkg\n  version: v1.0.0,\n  func: Run\n  raw: _ = 0\n",
			wantErr: "non-empty start and end bounds",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			file, err := ParseFile([]byte(test.content))
			require.NoError(t, err)

			rules, err := file.Rules()
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				return
			}
			require.NoError(t, err)
			require.Len(t, rules, 1)
			assert.IsType(t, test.wantType, rules[0])
		})
	}
}

func TestFileRules_InjectCodeKeepsSignatureFilters(t *testing.T) {
	file, err := ParseFile([]byte(`rule:
  target: example.com/pkg
  where:
    func: Process
    signature:
      args: [context.Context]
    signature_contains:
      args: [context.Context]
    param: context.Context
    result: error
    last_result: error
  do:
    - inject_code:
        raw: _ = 0
`))
	require.NoError(t, err)

	rules, err := file.Rules()
	require.NoError(t, err)
	require.Len(t, rules, 1)
	raw, ok := rules[0].(*InstRawRule)
	require.True(t, ok)
	require.NotNil(t, raw.Signature)
	assert.Equal(t, []string{"context.Context"}, raw.Signature.Args)
	require.NotNil(t, raw.SignatureContains)
	assert.Equal(t, []string{"context.Context"}, raw.SignatureContains.Args)
	assert.Equal(t, "context.Context", raw.Param)
	assert.Equal(t, "error", raw.Result)
	assert.Equal(t, "error", raw.LastResult)
}

func TestFileRules_Order(t *testing.T) {
	tests := []struct {
		name      string
		content   string
		wantOrder []int
		wantErr   string
	}{
		{
			name:      "inject_code",
			content:   "rule:\n  target: main\n  where:\n    func: main\n  do:\n    - inject_code:\n        raw: _ = 0\n        order: 50\n",
			wantOrder: []int{50},
		},
		{
			name: "expand_directive",
			content: "rule:\n  target: main\n  where:\n    directive: otelc:span\n" +
				"  do:\n    - expand_directive:\n        template: _ = 0\n        order: -10\n",
			wantOrder: []int{-10},
		},
		{
			name:      "map form",
			content:   "rule:\n  target: main\n  where:\n    func: main\n  do:\n    inject_code:\n      raw: _ = 0\n      order: 7\n",
			wantOrder: []int{7},
		},
		{
			name: "each do item keeps its own order",
			content: "rule:\n  target: main\n  where:\n    func: main\n  do:\n" +
				"    - inject_code:\n        raw: _ = 1\n        order: 2\n" +
				"    - inject_code:\n        raw: _ = 2\n",
			wantOrder: []int{2, 0},
		},
		{
			name: "inject_hooks",
			content: "rule:\n  target: main\n  where:\n    func: main\n" +
				"  do:\n    - inject_hooks:\n        before: Before\n        path: example.com/hooks\n        order: 1\n",
			wantErr: `do[0]: modifier "inject_hooks" does not accept order`,
		},
		{
			name: "add_struct_fields",
			content: "rule:\n  target: main\n  where:\n    struct: Server\n" +
				"  do:\n    add_struct_fields:\n      new_field:\n        - name: X\n          type: int\n      order: 1\n",
			wantErr: `modifier "add_struct_fields" does not accept order`,
		},
		{
			name:    "top level",
			content: "rule:\n  target: main\n  order: 1\n  where:\n    func: main\n  do:\n    - inject_code:\n        raw: _ = 0\n",
			wantErr: "order must be set on a do modifier",
		},
		{
			name:    "flat inject_hooks",
			content: "rule:\n  target: main\n  func: main\n  before: Before\n  path: example.com/hooks\n  order: 1\n",
			wantErr: "order must be set on a do modifier",
		},
		{
			name:    "flat inject_code",
			content: "rule:\n  target: main\n  func: main\n  raw: _ = 0\n  order: 1\n",
			wantErr: "order must be set on a do modifier",
		},
		{
			name:    "string",
			content: "rule:\n  target: main\n  where:\n    func: main\n  do:\n    - inject_code:\n        raw: _ = 0\n        order: high\n",
			wantErr: "order must be an integer, got high",
		},
		{
			name:    "float",
			content: "rule:\n  target: main\n  where:\n    func: main\n  do:\n    - inject_code:\n        raw: _ = 0\n        order: 1.5\n",
			wantErr: "order must be an integer, got 1.5",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			file, err := ParseFile([]byte(test.content))
			require.NoError(t, err)

			rules, err := file.Rules()
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				return
			}
			require.NoError(t, err)
			got := make([]int, 0, len(rules))
			for _, r := range rules {
				got = append(got, r.GetOrder())
			}
			assert.Equal(t, test.wantOrder, got)
		})
	}
}

// TestFileRules_RequiredModifiers loads a rule with required: true for every
// modifier: the modifiers acceptsRequired lists must load it, and the others
// must be rejected.
func TestFileRules_RequiredModifiers(t *testing.T) {
	// The where and do of a minimal valid rule for each modifier.
	rules := map[modifier]string{
		modifierInjectHooks: "  where:\n    func: main\n" +
			"  do:\n    - inject_hooks:\n        before: Before\n        path: example.com/hooks\n",
		modifierInjectCode: "  where:\n    func: main\n" +
			"  do:\n    - inject_code:\n        raw: _ = 0\n",
		modifierAddStructFields: "  where:\n    struct: S\n" +
			"  do:\n    - add_struct_fields:\n        new_field:\n          - name: X\n            type: int\n",
		modifierAssignValue: "  where:\n    kind: var\n    identifier: X\n" +
			"  do:\n    - assign_value:\n        replace: nil\n",
		modifierAddFile: "  do:\n    - add_file:\n        file: helpers.go\n        path: example.com/helpers\n",
		modifierWrapCall: "  where:\n    function_call: net/http.Get\n" +
			"  do:\n    - wrap_call:\n        replace: traced({{ . }})\n",
		modifierExpandDirective: "  where:\n    directive: otelc:span\n" +
			"  do:\n    - expand_directive:\n        template: _ = 0\n",
		modifierSetFields: "  where:\n    struct_literal: net/http.Transport\n" +
			"  do:\n    - set_fields:\n        field:\n          - name: X\n            value: \"1\"\n",
		modifierWrapLiteral: "  where:\n    struct_literal: net/http.Transport\n" +
			"  do:\n    - wrap_literal:\n        value: wrap({{ . }})\n",
		modifierExposeVars: "  do:\n    - expose_vars:\n        names: [X]\n",
	}

	for _, m := range allModifiers() {
		t.Run(string(m), func(t *testing.T) {
			body, ok := rules[m]
			require.True(t, ok, "add a minimal rule for modifier %q to this test", m)
			file, err := ParseFile([]byte("rule:\n  target: main\n  required: true\n" + body))
			require.NoError(t, err)

			loaded, err := file.Rules()
			if !acceptsRequired(string(m)) {
				require.ErrorContains(t, err,
					fmt.Sprintf("do[0]: modifier %q does not accept required; only "+
						`"inject_hooks", "inject_code", "add_struct_fields", "assign_value" accept it`, m))
				return
			}
			require.NoError(t, err)
			require.Len(t, loaded, 1)
			assert.True(t, loaded[0].IsRequired())
		})
	}
}

func TestFileRules_Required(t *testing.T) {
	tests := []struct {
		name         string
		content      string
		wantRequired []bool
		wantErr      string
	}{
		{
			name: "map form",
			content: "rule:\n  target: main\n  required: true\n  where:\n    func: main\n" +
				"  do:\n    inject_code:\n      raw: _ = 0\n",
			wantRequired: []bool{true},
		},
		{
			name: "false",
			content: "rule:\n  target: main\n  required: false\n  where:\n    func: main\n" +
				"  do:\n    - inject_code:\n        raw: _ = 0\n",
			wantRequired: []bool{false},
		},
		{
			name: "map form with a modifier that does not accept it",
			content: "rule:\n  target: main\n  required: true\n  where:\n    directive: otelc:span\n" +
				"  do:\n    expand_directive:\n      template: _ = 0\n",
			wantErr: `modifier "expand_directive" does not accept required`,
		},
		{
			name: "false with a modifier that does not accept it",
			content: "rule:\n  target: main\n  required: false\n  where:\n    function_call: net/http.Get\n" +
				"  do:\n    - wrap_call:\n        replace: traced({{ . }})\n",
			wantErr: `do[0]: modifier "wrap_call" does not accept required`,
		},
		{
			name: "second do item does not accept it",
			content: "rule:\n  target: main\n  required: true\n  where:\n    func: main\n" +
				"  do:\n    - inject_code:\n        raw: _ = 0\n" +
				"    - add_file:\n        file: helpers.go\n        path: example.com/helpers\n",
			wantErr: `do[1]: modifier "add_file" does not accept required`,
		},
		{
			name:    "flat rule",
			content: "rule:\n  target: main\n  func: main\n  raw: _ = 0\n  required: true\n",
			wantErr: "required can only be set on a structured rule with where and do",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			file, err := ParseFile([]byte(test.content))
			require.NoError(t, err)

			rules, err := file.Rules()
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				return
			}
			require.NoError(t, err)
			got := make([]bool, 0, len(rules))
			for _, r := range rules {
				got = append(got, r.IsRequired())
			}
			assert.Equal(t, test.wantRequired, got)
		})
	}
}

func TestFileRulesDecodeError(t *testing.T) {
	var node yaml.Node
	require.NoError(t, yaml.Unmarshal([]byte("- value"), &node))
	file := File{Entries: []Entry{{Name: "rule", Node: *node.Content[0]}}}

	_, err := file.Rules()
	require.ErrorContains(t, err, "parsing rule")
}

func TestFileRules_RequiredWithIsTest(t *testing.T) {
	const wantErr = "required cannot be combined with where.file.is_test\nline 2"
	tests := []struct {
		name     string
		required string
		file     string
		wantErr  string
	}{
		{name: "is_test true", required: "true", file: "{is_test: true}", wantErr: wantErr},
		{name: "is_test false", required: "true", file: "{is_test: false}", wantErr: wantErr},
		{name: "in all-of", required: "true", file: "{all-of: [{has_func: F}, {is_test: true}]}", wantErr: wantErr},
		{name: "in one-of", required: "true", file: "{one-of: [{has_func: F}, {is_test: true}]}", wantErr: wantErr},
		{name: "in not", required: "true", file: "{not: {is_test: true}}", wantErr: wantErr},
		{name: "nested", required: "true", file: "{all-of: [{not: {one-of: [{is_test: true}]}}]}", wantErr: wantErr},
		{name: "not required", required: "false", file: "{is_test: true}"},
		{name: "other predicates", required: "true", file: "{all-of: [{has_func: F}, {not: {has_struct: S}}]}"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			file, err := ParseFile([]byte("rule:\n  target: main\n  required: " + test.required +
				"\n  where:\n    func: F\n    file: " + test.file +
				"\n  do:\n    - inject_code:\n        raw: _ = 0\n"))
			require.NoError(t, err)

			rules, err := file.Rules()
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Len(t, rules, 1)
		})
	}
}

func TestFileRules_RequiredWithImplements(t *testing.T) {
	const wantErr = "required cannot be combined with *_implements selectors"
	tests := []struct {
		name     string
		required string
		selector string
		wantErr  string
	}{
		{name: "param_implements", required: "true", selector: "param_implements", wantErr: wantErr},
		{name: "result_implements", required: "true", selector: "result_implements", wantErr: wantErr},
		{name: "last_result_implements", required: "true", selector: "last_result_implements", wantErr: wantErr},
		{name: "not required", required: "false", selector: "last_result_implements"},
		{name: "other signature filter", required: "true", selector: "last_result"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			file, err := ParseFile([]byte("rule:\n  target: main\n  required: " + test.required +
				"\n  where:\n    func: F\n    " + test.selector + ": error" +
				"\n  do:\n    - inject_hooks:\n        before: Before\n        path: example.com/hooks\n"))
			require.NoError(t, err)

			rules, err := file.Rules()
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				require.ErrorContains(t, err, "line 2")
				return
			}
			require.NoError(t, err)
			assert.Len(t, rules, 1)
		})
	}
}

func TestFileRules_RequiredWithStructImplements(t *testing.T) {
	const wantErr = "required cannot be combined with struct.implements selector"
	tests := []struct {
		name     string
		required string
		selector string
		wantErr  string
	}{
		{name: "implements only", required: "true", selector: "{implements: io.Closer}", wantErr: wantErr},
		{
			name:     "exported and implements",
			required: "true",
			selector: "{exported: true, implements: io.Closer}",
			wantErr:  wantErr,
		},
		{name: "not required", required: "false", selector: "{implements: io.Closer}"},
		{name: "exported only", required: "true", selector: "{exported: true}"},
		{name: "exact name", required: "true", selector: "Conn"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			file, err := ParseFile([]byte("rule:\n  target: main\n  required: " + test.required +
				"\n  where:\n    struct: " + test.selector +
				"\n  do:\n    - add_struct_fields:\n        new_field:\n          - name: otelState\n            type: any\n"))
			require.NoError(t, err)

			rules, err := file.Rules()
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				require.ErrorContains(t, err, "line 2")
				return
			}
			require.NoError(t, err)
			assert.Len(t, rules, 1)
		})
	}
}

func TestFileRulesIncludesLineAndRejectsUnknownPayloadKeys(t *testing.T) {
	file, err := ParseFile([]byte(`good_rule:
  target: main
  where:
    func: Run
  do:
    - inject_code:
        raw: _ = 0

typo_payload:
  target: net/http
  where:
    func: ServeHTTP
  do:
    - inject_hooks:
        xbefore: BeforeServeHTTP
        path: example.com/hooks
`))
	require.NoError(t, err)

	_, err = file.Rules()
	require.ErrorContains(t, err, "line ")
	require.ErrorContains(t, err, `field xbefore not found`)
	require.ErrorContains(t, err, `did you mean "before"`)
}

func TestFileRulesDecodeErrorLocation(t *testing.T) {
	const header = `version: v1.0.0

# The first rule is valid.
a_good:
  target: main
  where:
    func: Run
  do:
    - inject_hooks:
        before: BeforeRun
        path: example.com/hooks

b_bad:
  target: main
`
	tests := []struct {
		name string
		path string
		body string
		want string
	}{
		{
			name: "typo deep inside a later rule",
			path: "rules/otelc.yaml",
			body: `  where:
    func: Run
  do:
    - inject_hooks:
        path: example.com/hooks
        xbefore: BeforeRun
`,
			want: `rules/otelc.yaml:20:9: rule "b_bad": field xbefore not found in type rule.InstFuncRule (did you mean "before"?)`,
		},
		{
			name: "no path",
			body: `  where:
    func: Run
  do:
    - inject_hooks:
        path: example.com/hooks
        xbefore: BeforeRun
`,
			want: `line 20:9: rule "b_bad": field xbefore not found in type rule.InstFuncRule (did you mean "before"?)`,
		},
		{
			name: "every unknown field has its own line",
			path: "otelc.yaml",
			body: `  where:
    func: Run
  do:
    - inject_hooks:
        pth: example.com/hooks

        xbefore: BeforeRun
`,
			want: `otelc.yaml:19:9: rule "b_bad": field pth not found in type rule.InstFuncRule (did you mean "path"?)` + "\n" +
				`otelc.yaml:21:9: rule "b_bad": field xbefore not found in type rule.InstFuncRule (did you mean "before"?)`,
		},
		{
			name: "field valid in an earlier modifier",
			path: "otelc.yaml",
			body: `  where:
    func: Run
  do:
    - inject_hooks:
        before: BeforeRun
        path: example.com/hooks
    - inject_code:
        raw: _ = 0
        before: BeforeRun
`,
			want: `otelc.yaml:23:9: rule "b_bad": field before not found in type rule.InstRawRule`,
		},
		{
			name: "selector not supported by the modifier",
			path: "otelc.yaml",
			body: `  where:
    func: Run
    kind: var
  do:
    - inject_hooks:
        before: BeforeRun
        path: example.com/hooks
`,
			want: `otelc.yaml:17:5: rule "b_bad": field kind not found in type rule.InstFuncRule`,
		},
		{
			name: "flat rule",
			path: "otelc.yaml",
			body: `  func: Run
  path: example.com/hooks
  xbefore: BeforeRun
`,
			want: `otelc.yaml:17:3: rule "b_bad": field xbefore not found in type rule.InstFuncRule (did you mean "before"?)`,
		},
		{
			name: "wrong value type uses the start of the rule",
			path: "otelc.yaml",
			body: `  where:
    func: Run
  do:
    - inject_hooks:
        before: [BeforeRun]
        path: example.com/hooks
`,
			want: `otelc.yaml:14: rule "b_bad": cannot unmarshal !!seq into string`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			file, err := ParseFile([]byte(header + test.body))
			require.NoError(t, err)
			file.Path = test.path

			_, err = file.Rules()
			require.EqualError(t, err, test.want)
		})
	}
}

func TestEntryLocateFieldFallsBackToRuleStart(t *testing.T) {
	file, err := ParseFile([]byte("version: v1.0.0\n\nrule:\n  target: main\n  func: Run\n  raw: _ = 0\n"))
	require.NoError(t, err)
	require.Len(t, file.Entries, 1)

	assert.Equal(t, Diagnostic{Line: 4}, file.Entries[0].locateField("missing"))
}

func TestFileRulesErrorNamesFileAndRule(t *testing.T) {
	file, err := ParseFile(
		[]byte("rule:\n  target: main\n  where:\n    fnc: Run\n  do:\n    - inject_code:\n        raw: _ = 0\n"),
	)
	require.NoError(t, err)
	file.Path = "rules/otelc.yaml"

	_, err = file.Rules()
	require.ErrorContains(t, err, `unsupported where key "fnc"`)
	require.ErrorContains(t, err, "line 2")
	require.ErrorContains(t, err, `rule "rule" in rules/otelc.yaml`)
}

func TestFileRulesWhereOneOfMethodCallAndStructLiteral(t *testing.T) {
	t.Run("expands method_call one-of alternatives", func(t *testing.T) {
		file, err := ParseFile([]byte(`wrap_zap_logs:
  target: main
  where:
    one-of:
      - method_call: go.uber.org/zap.*Logger.Debug
      - method_call: go.uber.org/zap.*Logger.Info
  do:
    - wrap_call:
        replace: "{{ .CallReceiver }}.With(fields...).{{ .CallMethodName }}({{ .CallArguments }})"
`))
		require.NoError(t, err)

		rules, err := file.Rules()
		require.NoError(t, err)
		require.Len(t, rules, 2)

		first, ok := rules[0].(*InstCallRule)
		require.True(t, ok)
		assert.Equal(t, "wrap_zap_logs", first.GetName())
		assert.Equal(t, "go.uber.org/zap", first.ImportPath)
		assert.Equal(t, "*Logger", first.RecvType)
		assert.Equal(t, "Debug", first.FuncName)

		second, ok := rules[1].(*InstCallRule)
		require.True(t, ok)
		assert.Equal(t, "wrap_zap_logs", second.GetName())
		assert.Equal(t, "Info", second.FuncName)
	})

	t.Run("expands struct_literal one-of alternatives", func(t *testing.T) {
		file, err := ParseFile([]byte(`mark_http_literals:
  target: main
  where:
    one-of:
      - struct_literal: net/http.Client
      - struct_literal: net/http.Transport
  do:
    - wrap_literal:
        pointer: "wrap({{ . }})"
`))
		require.NoError(t, err)

		rules, err := file.Rules()
		require.NoError(t, err)
		require.Len(t, rules, 2)

		first, ok := rules[0].(*InstLitRule)
		require.True(t, ok)
		assert.Equal(t, "mark_http_literals", first.GetName())
		assert.Equal(t, "net/http", first.ImportPath)
		assert.Equal(t, "Client", first.TypeName)

		second, ok := rules[1].(*InstLitRule)
		require.True(t, ok)
		assert.Equal(t, "mark_http_literals", second.GetName())
		assert.Equal(t, "Transport", second.TypeName)
	})

	t.Run("rejects mismatched placeholder and null selector in one-of", func(t *testing.T) {
		for _, content := range []string{
			"bad_fn:\n  target: main\n  where:\n    one-of:\n      - function_call: net/http.Get\n  do:\n    - wrap_call:\n        replace: \"w.{{ .CallMethodName }}({{ .CallArguments }})\"\n",
			"bad_method:\n  target: main\n  where:\n    one-of:\n      - method_call: go.uber.org/zap.*Logger.Info\n  do:\n    - wrap_call:\n        replace: \"{{ .CallReceiver }}.{{ .CallFuncName }}({{ .CallArguments }})\"\n",
			"null_entry:\n  target: main\n  where:\n    one-of:\n      - method_call:\n  do:\n    - wrap_call:\n        replace: \"wrap({{ . }})\"\n",
		} {
			file, err := ParseFile([]byte(content))
			require.NoError(t, err)
			_, err = file.Rules()
			require.Error(t, err)
		}
	})
}

func TestCheckVersion(t *testing.T) {
	tests := []struct {
		name     string
		current  string
		required string
		wantErr  bool
	}{
		{name: "equal", current: "v1.1.0", required: "v1.1.0"},
		{name: "newer", current: "v1.2.0", required: "v1.1.0"},
		{name: "older", current: "v1.0.0", required: "v1.1.0", wantErr: true},
		{name: "prerelease older", current: "v1.1.0-rc.1", required: "v1.1.0", wantErr: true},
		{name: "development default", current: "v0.0.0", required: "v9.0.0"},
		{name: "devel", current: "(devel)", required: "v9.0.0"},
		{name: "empty", current: "", required: "v9.0.0"},
		{name: "custom development build", current: "custom", required: "v9.0.0"},
		{
			name:     "pseudo version",
			current:  "v1.1.1-0.20260827000000-abcdefabcdef",
			required: "v9.0.0",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := CheckVersion(test.current, test.required)
			if test.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
		})
	}
}

func entryNames(entries []Entry) []string {
	if entries == nil {
		return nil
	}
	names := make([]string, len(entries))
	for i, entry := range entries {
		names[i] = entry.Name
	}
	return names
}

func TestFileRules_AddStructFieldsKeepsAccessors(t *testing.T) {
	content := []byte(`slot:
  target: example.com/lib
  where:
    struct: Conn
  do:
    - add_struct_fields:
        new_field:
          - name: otelState
            type: any
            accessors: true
`)
	assert.Empty(t, Lint(content), "accessors must be a known new_field key for the linter")

	file, err := ParseFile(content)
	require.NoError(t, err)
	rules, err := file.Rules()
	require.NoError(t, err)
	require.Len(t, rules, 1)
	r, ok := rules[0].(*InstStructRule)
	require.True(t, ok, "got %T", rules[0])
	require.Len(t, r.NewField, 1)
	assert.True(t, r.NewField[0].Accessors)
}
