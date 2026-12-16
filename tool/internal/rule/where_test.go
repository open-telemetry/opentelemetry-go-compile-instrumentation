// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package rule

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWhereOneOfExpansion(t *testing.T) {
	t.Run("func alternatives inherit sibling selectors and file filter", func(t *testing.T) {
		f, err := ParseFile([]byte(`multi_func:
  target: database/sql
  where:
    recv: "*DB"
    file:
      has_func: Open
    one-of:
      - func: Query
      - func: Exec
  do:
    - inject_hooks:
        before: BeforeDB
        path: example.com/sql
`))
		require.NoError(t, err)
		rules, err := f.Rules()
		require.NoError(t, err)
		require.Len(t, rules, 2)

		r0, ok := rules[0].(*InstFuncRule)
		require.True(t, ok)
		assert.Equal(t, "Query", r0.Func)
		assert.Equal(t, "*DB", r0.Recv)
		require.NotNil(t, r0.Where)
		require.NotNil(t, r0.Where.File)
		assert.Equal(t, "Open", r0.Where.File.HasFunc)

		r1, ok := rules[1].(*InstFuncRule)
		require.True(t, ok)
		assert.Equal(t, "Exec", r1.Func)
		assert.Equal(t, "*DB", r1.Recv)
		require.NotNil(t, r1.Where)
		require.NotNil(t, r1.Where.File)
		assert.Equal(t, "Open", r1.Where.File.HasFunc)
	})

	t.Run("function_call alternatives expand with cartesian product of do modifiers", func(t *testing.T) {
		f, err := ParseFile([]byte(`multi_call:
  target: main
  where:
    one-of:
      - function_call: net/http.Get
      - function_call: net/http.Post
  do:
    - wrap_call:
        replace: wrap1({{ . }})
    - wrap_call:
        replace: wrap2({{ . }})
`))
		require.NoError(t, err)
		rules, err := f.Rules()
		require.NoError(t, err)
		require.Len(t, rules, 4)

		got := make([][2]string, 0, len(rules))
		for _, r := range rules {
			cr, ok := r.(*InstCallRule)
			require.True(t, ok)
			got = append(got, [2]string{cr.FunctionCall, cr.Replace})
		}
		assert.Equal(t, [][2]string{
			{"net/http.Get", "wrap1({{ . }})"},
			{"net/http.Get", "wrap2({{ . }})"},
			{"net/http.Post", "wrap1({{ . }})"},
			{"net/http.Post", "wrap2({{ . }})"},
		}, got)
	})
}

func TestWhereValidationErrors(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		wantErr string
	}{
		{
			name: "where not a map",
			yaml: `r:
  target: main
  where: "func"
  do:
    - inject_code:
        raw: _ = 0
`,
			wantErr: "where must be a map",
		},
		{
			name: "target inside where",
			yaml: `r:
  target: main
  where:
    target: main
    func: Foo
  do:
    - inject_code:
        raw: _ = 0
`,
			wantErr: "target must be top-level, not inside where",
		},
		{
			name: "version inside where",
			yaml: `r:
  target: main
  where:
    version: "v1.0.0,v2.0.0"
    func: Foo
  do:
    - inject_code:
        raw: _ = 0
`,
			wantErr: "version must be top-level, not inside where",
		},
		{
			name: "where.file not a map",
			yaml: `r:
  target: main
  where:
    func: Foo
    file: "main.go"
  do:
    - inject_code:
        raw: _ = 0
`,
			wantErr: "where.file must be a map",
		},
		{
			name: "where.one-of not a list",
			yaml: `r:
  target: main
  where:
    one-of:
      func: Foo
  do:
    - inject_code:
        raw: _ = 0
`,
			wantErr: "where.one-of must be a list",
		},
		{
			name: "where.one-of empty",
			yaml: `r:
  target: main
  where:
    one-of: []
  do:
    - inject_code:
        raw: _ = 0
`,
			wantErr: "where.one-of must not be empty",
		},
		{
			name: "where.func combined with where.one-of",
			yaml: `r:
  target: main
  where:
    func: Foo
    one-of:
      - func: Bar
  do:
    - inject_code:
        raw: _ = 0
`,
			wantErr: "where.func cannot be used together with where.one-of",
		},
		{
			name: "where.function_call combined with where.one-of",
			yaml: `r:
  target: main
  where:
    function_call: net/http.Get
    one-of:
      - function_call: net/http.Post
  do:
    - wrap_call:
        replace: wrap({{ . }})
`,
			wantErr: "where.function_call cannot be used together with where.one-of",
		},
		{
			name: "where.one-of item not a map",
			yaml: `r:
  target: main
  where:
    one-of:
      - Foo
  do:
    - inject_code:
        raw: _ = 0
`,
			wantErr: "where.one-of[0] must be a map",
		},
		{
			name: "where.one-of item with multiple selectors",
			yaml: `r:
  target: main
  where:
    one-of:
      - func: Foo
        recv: "*T"
  do:
    - inject_code:
        raw: _ = 0
`,
			wantErr: "where.one-of[0] must set exactly one selector",
		},
		{
			name: "where.one-of unsupported selector",
			yaml: `r:
  target: main
  where:
    one-of:
      - struct: MyStruct
  do:
    - add_struct_fields:
        new_field:
          - name: X
            type: int
`,
			wantErr: `where.one-of[0]: selector "struct" is not supported`,
		},
		{
			name: "add_file rejects point selector in where",
			yaml: `r:
  target: main
  where:
    func: Foo
  do:
    - add_file:
        file: hook.go
        path: example.com/h
`,
			wantErr: "field func not found",
		},
		{
			name: "add_file accepts where.file predicate",
			yaml: `r:
  target: main
  where:
    file:
      has_func: init
  do:
    - add_file:
        file: hook.go
        path: example.com/h
`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, err := ParseFile([]byte(tt.yaml))
			require.NoError(t, err)
			rules, err := f.Rules()
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Len(t, rules, 1)
		})
	}
}
