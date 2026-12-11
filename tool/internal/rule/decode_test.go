// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package rule

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStrictDecodingRejectsUnknownFields(t *testing.T) {
	tests := []struct {
		name    string
		loader  func([]byte) error
		yaml    string
		wantErr string
	}{
		{
			name: "func rule unknown modifier field with suggestion",
			loader: func(b []byte) error {
				_, err := NewInstFuncRule(b, "r")
				return err
			},
			yaml:    "target: net/http\nfunc: ServeHTTP\nxbefore: BeforeServe\npath: example.com/hooks\n",
			wantErr: `did you mean "before"`,
		},
		{
			name: "func rule unknown signature key with suggestion",
			loader: func(b []byte) error {
				_, err := NewInstFuncRule(b, "r")
				return err
			},
			yaml:    "target: main\nfunc: Foo\nbefore: B\npath: example.com/h\nsignature:\n  arg: [context.Context]\n",
			wantErr: `did you mean "args"`,
		},
		{
			name: "func rule unknown where.file key with suggestion",
			loader: func(b []byte) error {
				_, err := NewInstFuncRule(b, "r")
				return err
			},
			yaml:    "target: main\nfunc: Foo\nbefore: B\npath: example.com/h\nwhere:\n  file:\n    has_fnuc: init\n",
			wantErr: `did you mean "has_func"`,
		},
		{
			name: "raw rule unknown field",
			loader: func(b []byte) error {
				_, err := NewInstRawRule(b, "r")
				return err
			},
			yaml:    "target: main\nfunc: Foo\nraw: _ = 0\nlangg: go1.22\n",
			wantErr: `did you mean "lang"`,
		},
		{
			name: "call rule unknown field",
			loader: func(b []byte) error {
				_, err := NewInstCallRule(b, "r")
				return err
			},
			yaml:    "target: main\nfunction_call: fmt.Println\nrepalce: fmt.Println({{ . }})\n",
			wantErr: `did you mean "replace"`,
		},
		{
			name: "lit rule unknown item field",
			loader: func(b []byte) error {
				_, err := NewInstLitRule(b, "r")
				return err
			},
			yaml:    "target: main\nstruct_literal: net/http.Transport\nfield:\n  - name: Internal\n    val: \"true\"\n",
			wantErr: `field val not found`,
		},
		{
			name: "decl rule unknown field",
			loader: func(b []byte) error {
				_, err := NewInstDeclRule(b, "r")
				return err
			},
			yaml:    "target: net/http\nkind: var\nidentifier: DefaultTransport\nrepalce: nil\n",
			wantErr: `did you mean "replace"`,
		},
		{
			name: "struct rule unknown field in new_field",
			loader: func(b []byte) error {
				_, err := NewInstStructRule(b, "r")
				return err
			},
			yaml:    "target: main\nstruct: S\nnew_field:\n  - xname: X\n    type: int\n",
			wantErr: `did you mean "name"`,
		},
		{
			name: "file rule unknown field",
			loader: func(b []byte) error {
				_, err := NewInstFileRule(b, "r")
				return err
			},
			yaml:    "target: main\nfile: hook.go\npath: example.com/h\nextra: true\n",
			wantErr: `field extra not found`,
		},
		{
			name: "directive rule unknown field",
			loader: func(b []byte) error {
				_, err := NewInstDirectiveRule(b, "r")
				return err
			},
			yaml:    "target: main\ndirective: otelc:span\ntemplat: _ = 0\n",
			wantErr: `did you mean "template"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.loader([]byte(tt.yaml))
			require.Error(t, err)
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}
