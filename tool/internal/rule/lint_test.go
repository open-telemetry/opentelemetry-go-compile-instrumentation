// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package rule_test

import (
	"strings"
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

func TestLintFile_AllowPreInitMustBeBoolean(t *testing.T) {
	valid := `rule:
  target: example.com/pkg
  where:
    func: New
  do:
    - inject_hooks:
        before: BeforeNew
        path: example.com/hooks
        allow_pre_init: true
`
	assert.Empty(t, rule.LintFile("valid.yaml", []byte(valid)))

	invalid := strings.Replace(valid, "allow_pre_init: true", "allow_pre_init: yes", 1)
	diags := rule.LintFile("invalid.yaml", []byte(invalid))
	require.Len(t, diags, 1)
	assert.Equal(t, 9, diags[0].Line)
	assert.Contains(t, diags[0].Message, "allow_pre_init must be a boolean")
}

func TestLintFile_EmptyDocument(t *testing.T) {
	assert.Empty(t, rule.LintFile("empty.yaml", []byte("# only comment\n")))
}

func TestLintFile_ReportsDocumentErrorsOnTheirLine(t *testing.T) {
	const validRule = "r:\n  target: main\n  where:\n    func: Run\n  do:\n    - inject_code:\n        raw: _ = 0\n"
	tests := []struct {
		name     string
		data     string
		wantLine int
		wantMsg  string
	}{
		{"tab indentation", validRule + "bad:\n\ttarget: main\n", 9, "cannot start any token"},
		{"wrong indentation", validRule + "bad:\n  target: main\n   where: {}\n", 10, "mapping values are not allowed"},
		{"second document", validRule + "---\nother:\n  target: main\n", 8, "second YAML document"},
		{"syntax error in second document", validRule + "---\nother:\n\ttarget: main\n", 10, "cannot start any token"},
		{"error without a line", validRule + "bad: *missing\n", 1, "unknown anchor"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			diags := rule.LintFile("f.yaml", []byte(tt.data))
			require.Len(t, diags, 1)
			assert.Equal(t, "f.yaml", diags[0].File)
			assert.Equal(t, tt.wantLine, diags[0].Line)
			assert.Contains(t, diags[0].Message, tt.wantMsg)
		})
	}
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
		{
			name: "required rejected with is_test",
			content: `rule_r:
  target: main
  required: true
  where:
    func: Foo
    file:
      is_test: true
  do:
    - inject_code:
        raw: _ = 0
`,
			wantCount:      1,
			wantSubstrings: []string{"required cannot be combined with where.file.is_test"},
			wantLines:      []int{6},
			wantSuggests:   []string{""},
		},
		{
			name: "required rejected with implements selectors",
			content: `rule_i:
  target: main
  required: true
  where:
    func: Foo
    last_result_implements: error
  do:
    - inject_hooks:
        before: Before
        path: example.com/hooks
`,
			wantCount:      1,
			wantSubstrings: []string{"required cannot be combined with *_implements selectors"},
			wantLines:      []int{1},
			wantSuggests:   []string{""},
		},
		{
			name: "required rejected with struct implements selector",
			content: `rule_s:
  target: main
  required: true
  where:
    struct:
      exported: true
      implements: io.Closer
  do:
    - add_struct_fields:
        new_field:
          - name: otelState
            type: any
`,
			wantCount:      1,
			wantSubstrings: []string{"required cannot be combined with struct.implements selector"},
			wantLines:      []int{5},
			wantSuggests:   []string{""},
		},
		{
			name: "required rejected with modifiers whose rule type does not support it",
			content: `rule_m:
  target: main
  required: true
  where:
    function_call: net/http.Get
  do:
    - wrap_call:
        replace: traced({{ . }})
rule_n:
  target: main
  required: true
  where:
    struct_literal: example.com/p.S
  do:
    - set_fields:
        field:
          - name: X
            value: "1"
`,
			wantCount: 2,
			wantSubstrings: []string{
				`modifier "wrap_call" does not accept required`,
				`modifier "set_fields" does not accept required`,
			},
			wantLines:    []int{3, 11},
			wantSuggests: []string{"", ""},
		},
		{
			name: "required must be a boolean",
			content: `rule_o:
  target: main
  required: "true"
  where:
    func: Foo
  do:
    - inject_hooks:
        before: B
        path: example.com/h
rule_p:
  target: main
  required: yes
  where:
    func: Foo
  do:
    - inject_hooks:
        before: B
        path: example.com/h
`,
			wantCount: 2,
			wantSubstrings: []string{
				"required must be a boolean",
				"required must be a boolean",
			},
			wantLines:    []int{3, 12},
			wantSuggests: []string{"", ""},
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

func joinDiagnostics(diags []rule.Diagnostic) string {
	lines := make([]string, len(diags))
	for i, d := range diags {
		lines[i] = d.String()
	}
	return strings.Join(lines, "\n")
}

func TestLint_AdditionalStructuralAndShapeCoverage(t *testing.T) {
	t.Run("diagnostic formatting variants", func(t *testing.T) {
		assert.Equal(
			t,
			`f.yaml:5: rule "r": msg`,
			rule.Diagnostic{File: "f.yaml", Line: 5, Rule: "r", Message: "msg"}.String(),
		)
		assert.Equal(t, `f.yaml: msg`, rule.Diagnostic{File: "f.yaml", Message: "msg"}.String())
		assert.Equal(t, `line 5:2: msg`, rule.Diagnostic{Line: 5, Column: 2, Message: "msg"}.String())
		assert.Equal(t, `line 5: msg`, rule.Diagnostic{Line: 5, Message: "msg"}.String())
		assert.Equal(t, `msg`, rule.Diagnostic{Message: "msg"}.String())
	})

	t.Run("root syntax, non-mapping, numeric keys, duplicates, and version errors", func(t *testing.T) {
		assert.NotEmpty(t, rule.Lint([]byte("rule: [")))
		assert.Contains(t, rule.Lint([]byte("- item"))[0].Message, "root must be a mapping")
		diags := rule.Lint([]byte("1: {}\nversion: 1\n"))
		require.Len(t, diags, 2)
		assert.Contains(t, diags[0].Message, "keys must be strings")
		assert.Contains(t, diags[1].Message, "must be a string")

		diags = rule.Lint([]byte("version: v1.0.0\nversion: v1.2.0\nr: []\n"))
		require.Len(t, diags, 2)
		assert.Contains(t, diags[0].Message, "already defined")
		assert.Contains(t, diags[1].Message, "must be a mapping")

		diags = rule.Lint([]byte(`version: "1.0.0"`))
		require.Len(t, diags, 1)
		assert.Contains(t, diags[0].Message, "not a valid release version")
	})

	t.Run("top-level structured keys, imports, order, and missing do", func(t *testing.T) {
		diags := rule.Lint([]byte(`r1:
  target: main
  order: 1
  1: bad
  inject_hooks: {}
  before: Foo
  imports:
    dup: a
    dup: b
    bad: ""
  where:
    func: Run
r2:
  target: main
  imports: not-a-map
  where:
    func: Run
  do:
    inject_hooks:
      before: B
      path: example.com/h
`))
		joined := joinDiagnostics(diags)
		assert.Contains(t, joined, "order must be set on a do modifier")
		assert.Contains(t, joined, "rule keys must be strings")
		assert.Contains(t, joined, `modifier "inject_hooks" must be nested inside do`)
		assert.Contains(t, joined, `modifier field "before" must be nested inside do`)
		assert.Contains(t, joined, `duplicate key "dup"`)
		assert.Contains(t, joined, `imports["bad"] must be a non-empty string`)
		assert.Contains(t, joined, "structured rule is missing do")
		assert.Contains(t, joined, "imports must be a map")
	})

	t.Run("where variants, file combinators, and do shape errors", func(t *testing.T) {
		diags := rule.Lint([]byte(`r_bad_where:
  target: main
  where: "bad"
  do: 42
r_where_details:
  target: main
  where:
    1: bad
    target: other
    version: v1.0.0
    inject_hooks: {}
    raw: x
    all-of: "bad"
    one-of:
      - func: Foo
    not:
      fnc: Foo
    signature: "bad"
    file: "bad"
  do: []
r_file_variants:
  target: main
  where:
    file: {}
  do: {}
r_file_details:
  target: main
  where:
    file:
      all-of: "not-list"
      has_func: 123
      is_test: "yes"
      has_package: "   "
  do:
    - "not-a-map"
    - inject_hooks: {}
      inject_code: {}
    - inject_hooks: "not-a-map"
    - inject_hooks:
        func: Foo
    - add_struct_fields:
        new_field: "bad"
    - set_fields:
        field:
          - bad
r_file_oneof_not:
  target: main
  where:
    file:
      one-of:
        - not:
            has_func: A
  do:
    add_file:
      file: a.go
      path: example.com/h
r_missing_where_for_hooks:
  target: main
  do:
    inject_hooks:
      before: B
      path: example.com/h
r_multi_do_map:
  target: main
  where:
    func: Run
  do:
    inject_hooks: {}
    inject_code: {}
`))
		joined := joinDiagnostics(diags)
		assert.Contains(t, joined, "where must be a map")
		assert.Contains(t, joined, "do must be a single-key map or a non-empty list")
		assert.Contains(t, joined, "where keys must be strings")
		assert.Contains(t, joined, "target must be top-level")
		assert.Contains(t, joined, "version must be top-level")
		assert.Contains(t, joined, `modifier "inject_hooks" belongs inside do`)
		assert.Contains(t, joined, `modifier field "raw" belongs inside do`)
		assert.Contains(t, joined, "where.all-of must be a list")
		assert.Contains(t, joined, `unknown where selector "fnc"`)
		assert.Contains(t, joined, "signature must be a map")
		assert.Contains(t, joined, "where.file must be a map")
		assert.Contains(t, joined, "do must not be empty")
		assert.Contains(t, joined, "where.file must specify at least one predicate")
		assert.Contains(t, joined, "where.file.all-of must be a list")
		assert.Contains(t, joined, "where.file.has_func must be a string")
		assert.Contains(t, joined, "where.file.is_test must be a boolean")
		assert.Contains(t, joined, "where.file.has_package cannot be empty")
		assert.Contains(t, joined, "where.file.all-of cannot be combined")
		assert.Contains(t, joined, "do[0] must be a single-key modifier object")
		assert.Contains(t, joined, "do[1] must contain exactly one modifier key")
		assert.Contains(t, joined, "do[2]: modifier payload must be a map")
		assert.Contains(t, joined, `selector "func" belongs inside where, not inject_hooks`)
		assert.Contains(t, joined, "new_field must be a list")
		assert.Contains(t, joined, "field[0] must be a map")
		assert.Contains(t, joined, `modifier "inject_hooks" requires func in where`)
		assert.Contains(t, joined, "do must contain exactly one modifier key when written as a map")
	})

	t.Run("multi-document rule files are rejected cleanly", func(t *testing.T) {
		yamlContent := `r1:
  target: main
  where:
    func: Run
  do:
    - inject_code:
        raw: _ = 0
---
r2:
  target: main
  where:
    func: Other
  do:
    - inject_code:
        raw: _ = 1
`
		diags := rule.LintFile("otelc.yaml", []byte(yamlContent))
		require.Len(t, diags, 1)
		assert.Contains(t, diags[0].Message, "second YAML document")
	})

	t.Run("yaml merge keys expand with explicit key precedence", func(t *testing.T) {
		yamlContent := `defaults_provider: &hooks_base
  target: main
  where:
    func: First
  do:
    - inject_hooks: &common_hooks
        path: example.com/hooks
        before: BeforeDefault

extra_provider:
  target: main
  where:
    func: Second
  do:
    - inject_hooks: &override_hooks
        path: example.com/override
        before: BeforeOverride

rule_override_merge:
  target: main
  where:
    func: Third
  do:
    - inject_hooks:
        <<: *common_hooks
        before: BeforeCustom

rule_sequence_and_where_merge:
  <<: *hooks_base
  target: custom/pkg
  do:
    - inject_hooks:
        <<: [*override_hooks, *common_hooks]
`
		diags := rule.LintFile("otelc.yaml", []byte(yamlContent))
		assert.Empty(t, diags, "diagnostics=%+v", diags)

		parsed, err := rule.ParseFile([]byte(yamlContent))
		require.NoError(t, err)
		rules, err := parsed.Rules()
		require.NoError(t, err)
		require.Len(t, rules, 4)

		badMerge := `base:
  target: main
  where:
    func: Foo
  do:
    - inject_hooks: &bad_hooks
        path: example.com/hooks
        xbefore: BeforeBad

merged_bad:
  target: main
  where:
    func: Bar
  do:
    - inject_hooks:
        <<: *bad_hooks
`
		badDiags := rule.Lint([]byte(badMerge))
		joined := joinDiagnostics(badDiags)
		assert.Contains(t, joined, `unknown field "xbefore" in modifier "inject_hooks"`)
		assert.Contains(t, joined, `did you mean "before"?`)
	})

	t.Run("cyclic aliases in where and where.file are rejected without recursion", func(t *testing.T) {
		cases := []struct {
			name    string
			content string
		}{
			{
				name: "where.not self cycle",
				content: `r:
  target: main
  where: &w
    func: F
    not: *w
  do:
    - inject_code:
        raw: _ = 0
`,
			},
			{
				name: "where.all-of cycle",
				content: `r:
  target: main
  where: &w
    all-of:
      - func: F
      - *w
  do:
    - inject_code:
        raw: _ = 0
`,
			},
			{
				name: "where.one-of cycle",
				content: `r:
  target: main
  where: &w
    one-of:
      - func: F
      - *w
  do:
    - inject_code:
        raw: _ = 0
`,
			},
			{
				name: "where.file cycle",
				content: `r:
  target: main
  where:
    file: &f
      has_func: Foo
      not: *f
  do:
    - add_file:
        file: a.go
        path: example.com/h
`,
			},
			{
				name: "where.file all-of cycle",
				content: `r:
  target: main
  where:
    file: &f
      all-of:
        - has_func: Foo
        - *f
  do:
    - add_file:
        file: a.go
        path: example.com/h
`,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				diags := rule.Lint([]byte(tc.content))
				require.NotEmpty(t, diags)
				assert.Contains(t, joinDiagnostics(diags), "cyclic YAML alias")
			})
		}

		// Non-cyclic shared aliases (DAG reuse) remain valid.
		dagYAML := `r:
  target: main
  where:
    file:
      all-of:
        - &leaf
          has_func: Init
        - *leaf
  do:
    - add_file:
        file: a.go
        path: example.com/h
`
		assert.Empty(t, rule.Lint([]byte(dagYAML)))
	})

	t.Run("semantic localization and null imports coverage", func(t *testing.T) {
		diags := rule.Lint([]byte(`r_null_imports:
  target: main
  imports: null
  where:
    file:
      all-of:
        - has_func: Init
      not:
        has_func: Other
  do:
    - add_file:
        file: a.go
        path: example.com/h
r_struct_bad_field:
  target: main
  where:
    struct: Svc
  do:
    - add_struct_fields:
        new_field:
          - name: 1bad
            type: int
r_lit_bad_field_type:
  target: main
  where:
    struct_literal: example.com/p.S
  do:
    - set_fields:
        field:
          - name: OkField
            type: invalid
            value: 1
r_flat_bad_lang:
  target: main
  func: Run
  raw: _ = 0
  lang: invalid-go
`))
		joined := joinDiagnostics(diags)
		assert.Contains(t, joined, "where.file.all-of cannot be combined")
		assert.Contains(t, joined, "1bad")
		assert.Contains(t, joined, "lang")
	})
}

func TestLintFile_InjectCodeWithoutFunc(t *testing.T) {
	valid := `wrap_errors:
  target: [$root, main]
  where:
    last_result: error
  do:
    - inject_code:
        raw: println("wrapped")

literals_only:
  target: main
  where:
    kind: func_literal
    signature_contains:
      returns: [error]
  do:
    - inject_code:
        raw: println("literal")

declarations_by_name:
  target: main
  where:
    func: Run
    kind: func
  do:
    - inject_code:
        raw: println("declaration")
`
	assert.Empty(t, rule.LintFile("otelc.yaml", []byte(valid)))

	missing := `no_selector:
  target: main
  where:
    kind: func_literal
  do:
    - inject_code:
        raw: println("x")
`
	diags := rule.LintFile("otelc.yaml", []byte(missing))
	require.Len(t, diags, 1)
	assert.Contains(
		t,
		diags[0].Message,
		`modifier "inject_code" requires func or signature or signature_contains or result or last_result or param in where`,
	)
}

func TestLint_OmitsRuleConstructorWrapper(t *testing.T) {
	tests := []struct {
		name    string
		fields  string
		wantMsg string
	}{
		{"func", "func: Run\n  before: B\n  path: \"\"", "path cannot be empty"},
		{"raw", "func: Run\n  raw: _ = 0\n  placement: sideways", "invalid placement value"},
		{"call", "function_call: net/http.Get\n  replace: nope()", "replace must contain a"},
		{"literal", "struct_literal: net/http.Server\n  value: nope", "value must contain"},
		{"decl", "identifier: X\n  kind: bogus", `kind "bogus" is invalid`},
		{"struct", "struct: S\n  new_field:\n    - name: 1bad\n      type: int", "is not a valid Go identifier"},
		{"file", "file: ../a.go\n  path: example.com/h", "cannot contain parent-directory traversal"},
		{"directive", "directive: \"\"\n  template: _ = 0", "directive cannot be empty"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			diags := rule.Lint([]byte("r:\n  target: main\n  " + tt.fields + "\n"))
			require.Len(t, diags, 1)
			assert.Equal(t, "r", diags[0].Rule)
			assert.Contains(t, diags[0].Message, tt.wantMsg)
			assert.NotContains(t, diags[0].Message, "invalid "+tt.name+" rule")
		})
	}

	t.Run("keeps the diagnostic position", func(t *testing.T) {
		diags := rule.Lint(
			[]byte("r:\n  target: main\n  do:\n    - add_file:\n        file: a.go\n        path: \"\"\n"),
		)
		require.Len(t, diags, 1)
		assert.Equal(t, 5, diags[0].Line)
		assert.Equal(t, 9, diags[0].Column)
		assert.NotContains(t, diags[0].Message, "invalid file rule")
	})
}

func TestLintFile_StructPatternSelectors(t *testing.T) {
	valid := `exact_struct:
  target: example.com/lib
  where:
    struct: Conn
  do:
    - add_struct_fields:
        new_field:
          - name: otelState
            type: any

exported_structs:
  target: example.com/lib
  where:
    struct:
      exported: true
  do:
    - add_struct_fields:
        new_field:
          - name: otelState
            type: any
            accessors: true

unexported_structs:
  target: example.com/lib
  where:
    struct:
      exported: false
  do:
    - add_struct_fields:
        new_field:
          - name: tag
            type: int

implements_only:
  target: example.com/lib
  where:
    struct:
      implements: io.Closer
  do:
    - add_struct_fields:
        new_field:
          - name: otelState
            type: any

combined_pattern:
  target: example.com/lib
  where:
    struct:
      exported: true
      implements: io.Closer
  do:
    - add_struct_fields:
        new_field:
          - name: otelState
            type: any
            accessors: true

dot_pkg_yaml:
  target: example.com/lib
  where:
    struct:
      implements: gopkg.in/yaml.v3.Unmarshaler
  do:
    - add_struct_fields:
        new_field:
          - name: otelState
            type: any

dot_pkg_nats:
  target: example.com/lib
  where:
    struct:
      implements: github.com/nats-io/nats.go.Msg
  do:
    - add_struct_fields:
        new_field:
          - name: otelState
            type: any
`
	assert.Empty(t, rule.LintFile("otelc.yaml", []byte(valid)))

	invalidCases := []struct {
		name           string
		whereBlock     string
		wantSubstring  string
		wantSuggestion string
		wantLine       int
	}{
		{
			name:          "empty filter object",
			whereBlock:    "    struct: {}",
			wantSubstring: "where.struct filter must specify at least one of exported or implements",
			wantLine:      4,
		},
		{
			name:          "empty string",
			whereBlock:    `    struct: "  "`,
			wantSubstring: "where.struct cannot be empty",
			wantLine:      4,
		},
		{
			name:          "sequence instead of string or map",
			whereBlock:    "    struct: [Conn, Pool]",
			wantSubstring: "where.struct must be a string or a filter map",
			wantLine:      4,
		},
		{
			name:          "non-string scalar",
			whereBlock:    "    struct: 42",
			wantSubstring: "where.struct must be a string or a filter map",
			wantLine:      4,
		},
		{
			name:           "unknown key exported typo",
			whereBlock:     "    struct:\n      export: true",
			wantSubstring:  `unknown field "export" in where.struct`,
			wantSuggestion: "exported",
			wantLine:       5,
		},
		{
			name:           "unknown key implements typo",
			whereBlock:     "    struct:\n      implement: io.Closer",
			wantSubstring:  `unknown field "implement" in where.struct`,
			wantSuggestion: "implements",
			wantLine:       5,
		},
		{
			name:          "non-boolean exported",
			whereBlock:    "    struct:\n      exported: \"true\"",
			wantSubstring: "where.struct.exported must be a boolean",
			wantLine:      5,
		},
		{
			name:          "non-string implements",
			whereBlock:    "    struct:\n      implements: 123",
			wantSubstring: "where.struct.implements must be a string",
			wantLine:      5,
		},
		{
			name:          "empty implements",
			whereBlock:    "    struct:\n      implements: \"\"",
			wantSubstring: "where.struct.implements cannot be empty",
			wantLine:      5,
		},
		{
			name:          "pointer implements",
			whereBlock:    "    struct:\n      implements: \"*io.Closer\"",
			wantSubstring: `where.struct.implements must name an interface type as [pkg.]Name, got "*io.Closer"`,
			wantLine:      5,
		},
		{
			name:          "slice implements",
			whereBlock:    "    struct:\n      implements: \"[]error\"",
			wantSubstring: `where.struct.implements must name an interface type as [pkg.]Name, got "[]error"`,
			wantLine:      5,
		},
		{
			name:          "trailing dot implements",
			whereBlock:    "    struct:\n      implements: \"io.\"",
			wantSubstring: `where.struct.implements must name an interface type as [pkg.]Name, got "io."`,
			wantLine:      5,
		},
		{
			name:          "leading dot implements",
			whereBlock:    "    struct:\n      implements: \".x.Closer\"",
			wantSubstring: `where.struct.implements must name an interface type as [pkg.]Name, got ".x.Closer"`,
			wantLine:      5,
		},
		{
			name:          "bare keyword implements",
			whereBlock:    "    struct:\n      implements: interface",
			wantSubstring: `where.struct.implements must name an interface type as [pkg.]Name, got "interface"`,
			wantLine:      5,
		},
		{
			name:          "duplicate key in filter",
			whereBlock:    "    struct:\n      exported: true\n      exported: false",
			wantSubstring: `duplicate key "exported"`,
			wantLine:      6,
		},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			content := "r:\n  target: example.com/lib\n  where:\n" + tc.whereBlock +
				"\n  do:\n    - add_struct_fields:\n        new_field:\n          - name: otelState\n            type: any\n"
			diags := rule.LintFile("otelc.yaml", []byte(content))
			require.Len(t, diags, 1)
			assert.Equal(t, tc.wantLine, diags[0].Line)
			assert.Contains(t, diags[0].Message, tc.wantSubstring)
			assert.Equal(t, tc.wantSuggestion, diags[0].Suggestion)
		})
	}
}

func TestLintFile_WhereModifierCompatDiagnosticsInFileOrder(t *testing.T) {
	yamlContent := `add_field:
  target: main
  where:
    struct: MyStruct
    func: Example
    recv: "*T"
    kind: var
    pattern: foo
  do:
    - add_struct_fields:
        new_field:
          - name: NewField
            type: string
`
	want := []string{"func", "recv", "kind", "pattern"}
	for range 30 {
		var got []string
		for _, d := range rule.Lint([]byte(yamlContent)) {
			if strings.Contains(d.Message, "is not valid with modifier") {
				got = append(got, d.Message)
			}
		}
		require.Len(t, got, len(want))
		for i, sel := range want {
			assert.Contains(t, got[i], "where."+sel+" ")
		}
		if t.Failed() {
			return
		}
	}
}

func TestLint_StructFilterNonStringKey(t *testing.T) {
	yamlContent := `bad_key:
  target: example.com/lib
  where:
    struct:
      1: true
  do:
    - add_struct_fields:
        new_field:
          - name: otelState
            type: any
`
	diags := rule.Lint([]byte(yamlContent))
	require.NotEmpty(t, diags)
	messages := make([]string, 0, len(diags))
	for _, d := range diags {
		messages = append(messages, d.Message)
	}
	assert.Contains(t, messages, "where.struct filter keys must be strings")
}
