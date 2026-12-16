// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package rule

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStrictDecodingRejectsUnknownFields(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		wantErr string
	}{
		{
			name: "func rule unknown modifier field with suggestion",
			yaml: `r:
  target: net/http
  where:
    func: ServeHTTP
  do:
    - inject_hooks:
        xbefore: BeforeServe
        path: example.com/hooks
`,
			wantErr: `did you mean "before"`,
		},
		{
			name: "func rule unknown signature key with suggestion",
			yaml: `r:
  target: main
  where:
    func: Foo
    signature:
      arg: [context.Context]
  do:
    - inject_hooks:
        before: B
        path: example.com/h
`,
			wantErr: `did you mean "args"`,
		},
		{
			name: "func rule unknown where.file key with suggestion",
			yaml: `r:
  target: main
  where:
    func: Foo
    file:
      has_fnuc: init
  do:
    - inject_hooks:
        before: B
        path: example.com/h
`,
			wantErr: `did you mean "has_func"`,
		},
		{
			name: "func rule unknown nested where.file all-of and not keys",
			yaml: `r:
  target: main
  where:
    func: Foo
    file:
      all-of:
        - not:
            has_strcut: S
  do:
    - inject_hooks:
        before: B
        path: example.com/h
`,
			wantErr: `did you mean "has_struct"`,
		},
		{
			name: "raw rule unknown field",
			yaml: `r:
  target: main
  where:
    func: Foo
  do:
    - inject_code:
        raw: _ = 0
        langg: go1.22
`,
			wantErr: `did you mean "lang"`,
		},
		{
			name: "call rule unknown field",
			yaml: `r:
  target: main
  where:
    function_call: fmt.Println
  do:
    - wrap_call:
        repalce: fmt.Println({{ . }})
`,
			wantErr: `did you mean "replace"`,
		},
		{
			name: "lit rule unknown item field",
			yaml: `r:
  target: main
  where:
    struct_literal: net/http.Transport
  do:
    - set_fields:
        field:
          - name: Internal
            val: "true"
`,
			wantErr: `field val not found`,
		},
		{
			name: "decl rule unknown field",
			yaml: `r:
  target: net/http
  where:
    kind: var
    identifier: DefaultTransport
  do:
    - assign_value:
        repalce: nil
`,
			wantErr: `did you mean "replace"`,
		},
		{
			name: "struct rule unknown field in new_field",
			yaml: `r:
  target: main
  where:
    struct: S
  do:
    - add_struct_fields:
        new_field:
          - xname: X
            type: int
`,
			wantErr: `did you mean "name"`,
		},
		{
			name: "file rule unknown field",
			yaml: `r:
  target: main
  do:
    - add_file:
        file: hook.go
        path: example.com/h
        extra: true
`,
			wantErr: `field extra not found`,
		},
		{
			name: "directive rule unknown field",
			yaml: `r:
  target: main
  where:
    directive: otelc:span
  do:
    - expand_directive:
        templat: _ = 0
`,
			wantErr: `did you mean "template"`,
		},
		{
			name: "unknown field with no close suggestion keeps bare unknown field error",
			yaml: `r:
  target: main
  where:
    struct: S
  do:
    - add_struct_fields:
        new_field:
          - name: X
            type: int
        zzzzzz_unknown_key: 1
`,
			wantErr: `field zzzzzz_unknown_key not found`,
		},
		{
			name: "wrap_literal rule unknown field",
			yaml: `r:
  target: main
  where:
    struct_literal: example.com/p.S
  do:
    - wrap_literal:
        pointr: wrap({{ . }})
`,
			wantErr: `did you mean "pointer"`,
		},
		{
			name: "where.file type mismatch reports decode error",
			yaml: `r:
  target: main
  where:
    file:
      is_test: notabool
  do:
    - add_file:
        file: hook.go
        path: example.com/h
`,
			wantErr: "cannot unmarshal",
		},
		{
			name: "unknown key inside where uses selector candidates",
			yaml: `r:
  target: main
  where:
    fnc: Foo
  do:
    - inject_hooks:
        before: B
        path: example.com/h
`,
			wantErr: `did you mean "func"`,
		},
		{
			name: "incompatible where selector for modifier rejected",
			yaml: `r:
  target: main
  where:
    struct: MyStruct
  do:
    - inject_hooks:
        before: B
        path: example.com/h
`,
			wantErr: `field struct not found`,
		},
		{
			name: "unknown top-level key with suggestion",
			yaml: `r:
  traget: main
  where:
    func: Foo
  do:
    - inject_code:
        raw: _ = 0
`,
			wantErr: `did you mean "target"`,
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
