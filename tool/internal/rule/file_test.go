// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package rule

import (
	"cmp"
	"slices"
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
			content:  "rule:\n  target: example.com/pkg\n  where:\n    struct: Server\n  do:\n    - add_struct_fields:\n        new_field:\n          - name: TraceID\n            type: string\n",
			wantType: &InstStructRule{},
		},
		{
			name:     "file",
			content:  "rule:\n  target: example.com/pkg\n  do:\n    - add_file:\n        file: hook.go\n        path: example.com/hooks\n",
			wantType: &InstFileRule{},
		},
		{
			name:     "directive",
			content:  "rule:\n  target: example.com/pkg\n  where:\n    directive: otelc:span\n  do:\n    - expand_directive:\n        template: _ = 0\n",
			wantType: &InstDirectiveRule{},
		},
		{
			name:     "raw",
			content:  "rule:\n  target: example.com/pkg\n  where:\n    func: Run\n  do:\n    - inject_code:\n        raw: _ = 0\n",
			wantType: &InstRawRule{},
		},
		{
			name:     "function",
			content:  "rule:\n  target: example.com/pkg\n  where:\n    func: Run\n  do:\n    - inject_hooks:\n        before: BeforeRun\n        path: example.com/hooks\n",
			wantType: &InstFuncRule{},
		},
		{
			name:     "function call",
			content:  "rule:\n  target: example.com/pkg\n  where:\n    function_call: net/http.Get\n  do:\n    - wrap_call:\n        replace: tracedGet({{ . }})\n",
			wantType: &InstCallRule{},
		},
		{
			name:     "method call",
			content:  "rule:\n  target: example.com/pkg\n  where:\n    method_call: go.uber.org/zap.Logger.Info\n  do:\n    - wrap_call:\n        replace: tracedInfo({{ . }})\n",
			wantType: &InstCallRule{},
		},
		{
			name:     "struct literal set_fields",
			content:  "rule:\n  target: example.com/pkg\n  where:\n    struct_literal: example.com/pkg.Client\n  do:\n    - set_fields:\n        field:\n          - name: Transport\n            value: tracedTransport\n",
			wantType: &InstLitRule{},
		},
		{
			name:     "struct literal wrap_literal",
			content:  "rule:\n  target: example.com/pkg\n  where:\n    struct_literal: example.com/pkg.Client\n  do:\n    - wrap_literal:\n        pointer: wrapClient({{ . }})\n",
			wantType: &InstLitRule{},
		},
		{
			name:     "identifier",
			content:  "rule:\n  target: example.com/pkg\n  where:\n    identifier: DefaultClient\n  do:\n    - assign_value:\n        replace: tracedClient\n",
			wantType: &InstDeclRule{},
		},
		{
			name:    "where target rejected",
			content: "rule:\n  target: example.com/pkg\n  where:\n    target: other.example/pkg\n  do:\n    inject_code:\n      raw: _ = 0\n",
			wantErr: "target must be top-level",
		},
		{
			name:    "where version rejected",
			content: "rule:\n  target: example.com/pkg\n  where:\n    version: v1.0.0,v2.0.0\n  do:\n    inject_code:\n      raw: _ = 0\n",
			wantErr: "version must be top-level",
		},
		{
			name:    "unknown where key rejected",
			content: "rule:\n  target: example.com/pkg\n  where:\n    bogus: foo\n  do:\n    inject_code:\n      raw: _ = 0\n",
			wantErr: `unsupported where key "bogus"`,
		},
		{
			name:    "non-map where rejected",
			content: "rule:\n  target: example.com/pkg\n  where: Run\n  do:\n    inject_code:\n      raw: _ = 0\n",
			wantErr: "where must be a map",
		},
		{
			name:    "non-map where.file rejected",
			content: "rule:\n  target: example.com/pkg\n  where:\n    file: main.go\n  do:\n    inject_code:\n      raw: _ = 0\n",
			wantErr: "where.file must be a map",
		},
		{
			name:    "constructor error",
			content: "rule:\n  target: example.com/pkg\n  where:\n    directive: ''\n  do:\n    - expand_directive:\n        template: _ = 0\n",
			wantErr: "directive",
		},
		{
			name:    "missing do",
			content: "rule:\n  target: example.com/pkg\n",
			wantErr: "missing do",
		},
		{
			name:    "legacy flat rule rejected",
			content: "rule:\n  target: example.com/pkg\n  func: Run\n  raw: _ = 0\n",
			wantErr: `unsupported top-level key "func"`,
		},
		{
			name:    "stray top-level flat field on structured rule rejected",
			content: "rule:\n  target: example.com/pkg\n  func: Stray\n  where:\n    func: Run\n  do:\n    - inject_code:\n        raw: _ = 0\n",
			wantErr: `unsupported top-level key "func"`,
		},
		{
			name:    "empty do sequence",
			content: "rule:\n  target: example.com/pkg\n  do: []\n",
			wantErr: "do must not be empty",
		},
		{
			name:    "empty do map",
			content: "rule:\n  target: example.com/pkg\n  do: {}\n",
			wantErr: "do must not be empty",
		},
		{
			name:    "do scalar rejected",
			content: "rule:\n  target: example.com/pkg\n  do: inject_code\n",
			wantErr: "do must be a single-key map or a non-empty list",
		},
		{
			name:    "do map with multiple modifiers rejected",
			content: "rule:\n  target: example.com/pkg\n  where:\n    func: Run\n  do:\n    inject_code:\n      raw: _ = 0\n    inject_hooks:\n      before: Before\n      path: example.com/hooks\n",
			wantErr: "use the sequence form for multiple modifiers",
		},
		{
			name:    "do sequence item with multiple modifiers rejected",
			content: "rule:\n  target: example.com/pkg\n  where:\n    func: Run\n  do:\n    - inject_code:\n        raw: _ = 0\n      inject_hooks:\n        before: Before\n",
			wantErr: "do[0]: must contain exactly one modifier key",
		},
		{
			name:    "do sequence item non-map rejected",
			content: "rule:\n  target: example.com/pkg\n  do:\n    - inject_code\n",
			wantErr: "do[0]: must be a single-key modifier object",
		},
		{
			name:    "unknown do modifier in sequence rejected",
			content: "rule:\n  target: example.com/pkg\n  do:\n    - inject_hook:\n        before: Before\n",
			wantErr: `do[0]: unsupported modifier "inject_hook"`,
		},
		{
			name:    "unknown do modifier in map rejected",
			content: "rule:\n  target: example.com/pkg\n  do:\n    inject_hook:\n      before: Before\n",
			wantErr: `unsupported modifier "inject_hook"`,
		},
		{
			name:    "non-map modifier payload rejected",
			content: "rule:\n  target: example.com/pkg\n  do:\n    - inject_code: _ = 0\n",
			wantErr: "do[0]: modifier payload must be a map",
		},
		{
			name:    "duplicate top-level key rejected",
			content: "rule:\n  target: example.com/a\n  target: example.com/b\n  where:\n    func: Run\n  do:\n    - inject_code:\n        raw: _ = 0\n",
			wantErr: `mapping key "target" already defined`,
		},
		{
			name:    "duplicate where key rejected",
			content: "rule:\n  target: example.com/pkg\n  where:\n    func: A\n    func: B\n  do:\n    - inject_code:\n        raw: _ = 0\n",
			wantErr: `mapping key "func" already defined in where`,
		},
		{
			name:    "duplicate modifier payload key rejected",
			content: "rule:\n  target: example.com/pkg\n  where:\n    func: Run\n  do:\n    - inject_code:\n        raw: _ = 1\n        raw: _ = 2\n",
			wantErr: `mapping key "raw" already defined in inject_code`,
		},
		{
			name:    "inject_code without func",
			content: "rule:\n  target: example.com/pkg\n  do:\n    - inject_code:\n        raw: _ = 0\n",
			wantErr: "func cannot be empty",
		},
		{
			name:    "empty target",
			content: "rule:\n  target: '  '\n  where:\n    func: Run\n  do:\n    - inject_code:\n        raw: _ = 0\n",
			wantErr: "empty target",
		},
		{
			name:    "invalid glob",
			content: "rule:\n  target: example.com/[pkg\n  where:\n    func: Run\n  do:\n    - inject_code:\n        raw: _ = 0\n",
			wantErr: "not a valid glob pattern",
		},
		{
			name:     "struct with target list",
			content:  "rule:\n  target:\n    - example.com/pkg\n    - not: example.com/pkg/internal\n  where:\n    struct: Server\n  do:\n    - add_struct_fields:\n        new_field:\n          - name: TraceID\n            type: string\n",
			wantType: &InstStructRule{},
		},
		{
			name:     "function call with target list",
			content:  "rule:\n  target: [$root, main]\n  where:\n    function_call: net/http.Get\n  do:\n    - wrap_call:\n        replace: tracedGet({{ . }})\n",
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
			content: "rule:\n  target:\n    - not: example.com/pkg\n  where:\n    func: Run\n  do:\n    - inject_code:\n        raw: _ = 0\n",
			wantErr: "selects no package",
		},
		{
			name:    "target list with an invalid entry",
			content: "rule:\n  target:\n    - skip: example.com/pkg\n  where:\n    func: Run\n  do:\n    - inject_code:\n        raw: _ = 0\n",
			wantErr: "must be a pattern or {not: pattern}",
		},
		{
			name:    "target list with an invalid glob",
			content: "rule:\n  target:\n    - example.com/pkg\n    - not: example.com/[pkg\n  where:\n    func: Run\n  do:\n    - inject_code:\n        raw: _ = 0\n",
			wantErr: "not a valid glob pattern",
		},
		{
			name:    "invalid version range",
			content: "rule:\n  target: example.com/pkg\n  version: v1.0.0,\n  where:\n    func: Run\n  do:\n    - inject_code:\n        raw: _ = 0\n",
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

func TestFileRulesDecodeError(t *testing.T) {
	var node yaml.Node
	require.NoError(t, yaml.Unmarshal([]byte("- value"), &node))
	file := File{Entries: []Entry{{Name: "rule", Node: *node.Content[0]}}}

	_, err := file.Rules()
	require.ErrorContains(t, err, `parsing rule "rule"`)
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

func TestFileRules_MultiModifierAndWhereFilter(t *testing.T) {
	file, err := ParseFile([]byte(`
multi_rule:
  target: database/sql
  version: v1.0.0,v2.0.0
  imports:
    fmt: fmt
  where:
    func: Open
    recv: "*DB"
    file:
      has_func: init
  do:
    - inject_hooks:
        before: BeforeOpen
        path: example.com/hooks
    - inject_code:
        raw: _ = fmt.Sprint()
        lang: go1.21
        order: 5
`))
	require.NoError(t, err)

	rules, err := file.Rules()
	require.NoError(t, err)
	require.Len(t, rules, 2)

	hookRule, ok := rules[0].(*InstFuncRule)
	require.True(t, ok)
	assert.Equal(t, "multi_rule", hookRule.GetName())
	assert.Equal(t, "database/sql", hookRule.GetTarget().String())
	assert.Equal(t, "v1.0.0,v2.0.0", hookRule.GetVersion())
	assert.Equal(t, "Open", hookRule.Func)
	assert.Equal(t, "*DB", hookRule.Recv)
	assert.Equal(t, "BeforeOpen", hookRule.Before)
	assert.Equal(t, "example.com/hooks", hookRule.Path)
	require.NotNil(t, hookRule.GetWhere())
	require.NotNil(t, hookRule.GetWhere().File)
	assert.Equal(t, "init", hookRule.GetWhere().File.HasFunc)
	// Point selectors must not leak into WhereDef.
	assert.Empty(t, hookRule.GetWhere().Func)
	assert.Empty(t, hookRule.GetWhere().Recv)

	rawRule, ok := rules[1].(*InstRawRule)
	require.True(t, ok)
	assert.Equal(t, "multi_rule", rawRule.GetName())
	assert.Equal(t, "Open", rawRule.Func)
	assert.Equal(t, "*DB", rawRule.Recv)
	assert.Equal(t, "_ = fmt.Sprint()", rawRule.Raw)
	assert.Equal(t, "go1.21", rawRule.Lang)
	assert.Equal(t, 5, rawRule.GetOrder())
	assert.Equal(t, map[string]string{"fmt": "fmt"}, rawRule.Imports)
	require.NotNil(t, rawRule.GetWhere())
	require.NotNil(t, rawRule.GetWhere().File)
	assert.Equal(t, "init", rawRule.GetWhere().File.HasFunc)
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

// splitFlatRule parses a flat rule YAML snippet into the base fields, where
// selector node, and typed action payload expected by the structured
// constructors. Production parsing only accepts the where/do shape (File.Rules);
// this lets per-rule constructor tests exercise the structured constructors directly.
func splitFlatRule[A any](yamlStr, name string, actionKeys ...string) (InstBaseRule, *yaml.Node, *A, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(yamlStr), &doc); err != nil {
		return InstBaseRule{}, nil, nil, err
	}
	if len(doc.Content) == 0 {
		return InstBaseRule{Name: name}, nil, new(A), nil
	}
	root := resolveAlias(doc.Content[0])
	if root == nil || root.Kind != yaml.MappingNode {
		return InstBaseRule{}, nil, nil, yaml.Unmarshal([]byte(yamlStr), &struct{}{})
	}

	baseNode := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	actionNode := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	whereNode := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}

	for i := 0; i+1 < len(root.Content); i += keyValuePairLen {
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
