// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package rule

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDoListParsingAndValidation(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		wantErr string
	}{
		{
			name: "empty do sequence",
			yaml: `r:
  target: main
  where:
    func: Foo
  do: []
`,
			wantErr: "do must not be empty",
		},
		{
			name: "empty do map",
			yaml: `r:
  target: main
  where:
    func: Foo
  do: {}
`,
			wantErr: "do must not be empty",
		},
		{
			name: "scalar do",
			yaml: `r:
  target: main
  where:
    func: Foo
  do: inject_code
`,
			wantErr: "do must be a single-key map or a non-empty list",
		},
		{
			name: "sequence item not a map",
			yaml: `r:
  target: main
  where:
    func: Foo
  do:
    - inject_code
`,
			wantErr: "do[0]: must be a single-key modifier object",
		},
		{
			name: "sequence item with multiple modifier keys",
			yaml: `r:
  target: main
  where:
    func: Foo
  do:
    - inject_code:
        raw: _ = 0
      inject_hooks:
        before: B
        path: example.com/h
`,
			wantErr: "do[0]: must contain exactly one modifier key",
		},
		{
			name: "map form with multiple modifier keys",
			yaml: `r:
  target: main
  where:
    func: Foo
  do:
    inject_code:
      raw: _ = 0
    inject_hooks:
      before: B
      path: example.com/h
`,
			wantErr: "do must contain exactly one modifier key when written as a map",
		},
		{
			name: "unknown modifier in sequence with suggestion",
			yaml: `r:
  target: main
  where:
    func: Foo
  do:
    - inject_hook:
        before: B
        path: example.com/h
`,
			wantErr: `did you mean "inject_hooks"`,
		},
		{
			name: "unknown modifier in map form without close match",
			yaml: `r:
  target: main
  where:
    func: Foo
  do:
    zzzz_unknown:
      raw: _ = 0
`,
			wantErr: `unsupported modifier "zzzz_unknown"`,
		},
		{
			name: "sequence modifier payload not a map",
			yaml: `r:
  target: main
  where:
    func: Foo
  do:
    - inject_code: "_ = 0"
`,
			wantErr: "do[0]: modifier payload must be a map",
		},
		{
			name: "map form modifier payload not a map",
			yaml: `r:
  target: main
  where:
    func: Foo
  do:
    inject_code: "_ = 0"
`,
			wantErr: "do modifier payload must be a map",
		},
		{
			name: "duplicate keys in modifier payload",
			yaml: `r:
  target: main
  where:
    func: Foo
  do:
    - inject_code:
        raw: _ = 0
        raw: _ = 1
`,
			wantErr: `mapping key "raw" already defined`,
		},
		{
			name: "order on unsupported modifier",
			yaml: `r:
  target: main
  where:
    func: Foo
  do:
    - inject_hooks:
        before: B
        path: example.com/h
        order: 1
`,
			wantErr: `modifier "inject_hooks" does not accept order`,
		},
		{
			name: "non-integer order",
			yaml: `r:
  target: main
  where:
    func: Foo
  do:
    - inject_code:
        raw: _ = 0
        order: "first"
`,
			wantErr: "order must be an integer",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, err := ParseFile([]byte(tt.yaml))
			require.NoError(t, err)
			_, err = f.Rules()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestDoMapShorthandAndAllModifiers(t *testing.T) {
	f, err := ParseFile([]byte(`r_hooks:
  target: main
  where:
    func: F
  do:
    inject_hooks:
      before: B
      path: example.com/h
r_wrap_lit:
  target: main
  where:
    struct_literal: net/http.Transport
  do:
    wrap_literal:
      pointer: wrap({{ . }})
`))
	require.NoError(t, err)
	rules, err := f.Rules()
	require.NoError(t, err)
	require.Len(t, rules, 2)
	_, ok := rules[0].(*InstFuncRule)
	assert.True(t, ok)
	lit, ok := rules[1].(*InstLitRule)
	require.True(t, ok)
	assert.Equal(t, "wrap({{ . }})", lit.Pointer)
}
