// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package rule_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/tool/internal/rule"
)

func TestLintFile_ValidStructuredRules(t *testing.T) {
	yamlContent := `version: "v1.2.0"

hook_open:
  target: database/sql
  version: v1.0.0,v2.0.0
  where:
    func: Open
    signature:
      args: [context.Context]
    file:
      all-of:
        - has_func: init
        - is_test: false
  do:
    - inject_hooks:
        before: BeforeOpen
        after: AfterOpen
        path: github.com/example/sql

inject_ordered_raw:
  target: [main, $root]
  where:
    func: Run
    pattern: '^println\("hi"\)$'
    placement: after
  do:
    - inject_code:
        raw: println("before")
        lang: go1.22
        order: 10
`
	diags := rule.LintFile("otelc.yaml", []byte(yamlContent))
	assert.Empty(t, diags)
}

func TestLintFile_EmptyDocument(t *testing.T) {
	assert.Empty(t, rule.LintFile("empty.yaml", []byte("# only comment\n")))
}

func TestLintFile_ReportsMultipleDiagnosticsWithLinesAndSuggestions(t *testing.T) {
	tests := []struct {
		name           string
		content        string
		wantCount      int
		wantSubstrings []string
		wantLines      []int
		wantSuggests   []string
	}{
		{
			name: "unknown where selector with suggestion",
			content: `rule_a:
  target: main
  where:
    fnc: Open
  do:
    - inject_hooks:
        before: BeforeOpen
        path: example.com/h
`,
			wantCount:      1,
			wantSubstrings: []string{`unknown where selector "fnc"`, `did you mean "func"?`},
			wantLines:      []int{4},
			wantSuggests:   []string{"func"},
		},
		{
			name: "unknown do modifier with suggestion",
			content: `rule_b:
  target: main
  where:
    func: Open
  do:
    inject_hook:
      before: BeforeOpen
      path: example.com/h
`,
			wantCount:      1,
			wantSubstrings: []string{`unsupported modifier "inject_hook"`, `did you mean "inject_hooks"?`},
			wantLines:      []int{6},
			wantSuggests:   []string{"inject_hooks"},
		},
		{
			name: "unknown modifier payload key with suggestion without missing before/after cascade",
			content: `rule_c:
  target: main
  where:
    func: Open
  do:
    - inject_hooks:
        xbefore: BeforeOpen
        path: example.com/h
`,
			wantCount:      1,
			wantSubstrings: []string{`unknown field "xbefore" in modifier "inject_hooks"`, `did you mean "before"?`},
			wantLines:      []int{7},
			wantSuggests:   []string{"before"},
		},
		{
			name: "unknown top-level key and misplaced selector",
			content: `rule_d:
  trget: main
  func: Open
  where:
    func: Open
  do:
    - inject_code:
        raw: _ = 0
`,
			wantCount:      2,
			wantSubstrings: []string{`unknown rule key "trget"`, `selector "func" must be nested inside where`},
			wantLines:      []int{2, 3},
			wantSuggests:   []string{"target", ""},
		},
		{
			name: "where.file unknown key, has_recv without has_func, and combinator conflict",
			content: `rule_e:
  target: main
  where:
    func: Open
    file:
      has_fnuc: init
  do:
    - inject_code:
        raw: _ = 0
rule_f:
  target: main
  where:
    file:
      has_recv: "*Server"
  do:
    - add_file:
        file: a.go
        path: example.com/h
rule_g:
  target: main
  where:
    file:
      all-of:
        - has_func: A
      has_package: main
  do:
    - add_file:
        file: b.go
        path: example.com/h
`,
			wantCount:      3,
			wantSubstrings: []string{`has_fnuc`, `has_recv requires where.file.has_func`, `all-of cannot be combined`},
			wantLines:      []int{6, 14, 23},
			wantSuggests:   []string{"has_func", "", ""},
		},
		{
			name: "incompatible where selector and missing required selector",
			content: `rule_h:
  target: main
  where:
    struct: Server
  do:
    - inject_hooks:
        before: B
        path: example.com/h
`,
			wantCount: 2,
			wantSubstrings: []string{
				`where.struct is not valid with modifier "inject_hooks"`,
				`requires func in where`,
			},
			wantLines:    []int{4, 6},
			wantSuggests: []string{"", ""},
		},
		{
			name: "modifier order restriction and type mismatch",
			content: `rule_i:
  target: main
  where:
    func: Foo
  do:
    - inject_hooks:
        before: B
        path: example.com/h
        order: 1
rule_j:
  target: main
  where:
    func: Foo
  do:
    - inject_code:
        raw: _ = 0
        order: high
`,
			wantCount: 2,
			wantSubstrings: []string{
				`modifier "inject_hooks" does not accept order`,
				`order must be an integer, got high`,
			},
			wantLines:    []int{9, 17},
			wantSuggests: []string{"", ""},
		},
		{
			name: "semantic errors localize to nested lines",
			content: `rule_k:
  target: main
  where:
    func: Foo
    pattern: "[unclosed"
  do:
    - inject_code:
        raw: _ = 0
rule_l:
  target: main
  where:
    struct_literal: example.com/p.T
  do:
    - set_fields:
        field:
          - name: 1bad
            value: "1"
`,
			wantCount:      2,
			wantSubstrings: []string{`invalid regex pattern`, `1bad`},
			wantLines:      []int{5, 16},
			wantSuggests:   []string{"", ""},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			diags := rule.LintFile("otelc.yaml", []byte(tt.content))
			require.Len(t, diags, tt.wantCount, "diagnostics=%+v", diags)
			for i, d := range diags {
				assert.Contains(t, d.String(), tt.wantSubstrings[i])
				assert.Equal(t, tt.wantLines[i], d.Line)
				assert.Equal(t, tt.wantSuggests[i], d.Suggestion)
			}
		})
	}
}

func TestLint_NestedWhereSignatureAndItemFields(t *testing.T) {
	yamlContent := `r1:
  target: main
  where:
    all-of:
      - func: Foo
        sig: {}
    signature:
      arg: [int]
  do:
    - inject_code:
        raw: _ = 0
r2:
  target: main
  where:
    struct: S
  do:
    - add_struct_fields:
        new_field:
          - xname: F
            typ: string
`
	diags := rule.Lint([]byte(yamlContent))
	require.Len(t, diags, 4, "diagnostics=%+v", diags)
	assert.Contains(t, diags[0].String(), `unknown where selector "sig"`)
	assert.Contains(t, diags[1].String(), `unknown field "arg" in signature`)
	assert.Equal(t, "args", diags[1].Suggestion)
	assert.Contains(t, diags[2].String(), `unknown field "xname" in new_field[0]`)
	assert.Equal(t, "name", diags[2].Suggestion)
	assert.Contains(t, diags[3].String(), `unknown field "typ" in new_field[0]`)
	assert.Equal(t, "type", diags[3].Suggestion)
}
