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
		{
			name: "func rule required typo with suggestion",
			loader: func(b []byte) error {
				_, err := NewInstFuncRule(b, "r")
				return err
			},
			yaml:    "target: main\nfunc: Foo\nbefore: B\npath: example.com/h\nrequird: true\n",
			wantErr: `did you mean "required"`,
		},
		{
			name: "raw rule required typo with suggestion",
			loader: func(b []byte) error {
				_, err := NewInstRawRule(b, "r")
				return err
			},
			yaml:    "target: main\nfunc: Foo\nraw: _ = 0\nrequird: true\n",
			wantErr: `did you mean "required"`,
		},
		{
			name: "decl rule required typo with suggestion",
			loader: func(b []byte) error {
				_, err := NewInstDeclRule(b, "r")
				return err
			},
			yaml:    "target: main\nkind: var\nidentifier: X\nreplace: nil\nrequird: true\n",
			wantErr: `did you mean "required"`,
		},
		{
			name: "struct rule required typo with suggestion",
			loader: func(b []byte) error {
				_, err := NewInstStructRule(b, "r")
				return err
			},
			yaml:    "target: main\nstruct: S\nrequird: true\n",
			wantErr: `did you mean "required"`,
		},
		{
			name: "unknown field with no close suggestion keeps bare unknown field error",
			loader: func(b []byte) error {
				_, err := NewInstStructRule(b, "r")
				return err
			},
			yaml:    "target: main\nstruct: S\nzzzzzz_unknown_key: 1\n",
			wantErr: `field zzzzzz_unknown_key not found`,
		},
		{
			name: "literal rule unknown field",
			loader: func(b []byte) error {
				_, err := NewInstLitRule(b, "r")
				return err
			},
			yaml:    "target: main\nstruct_literal: example.com/p.S\nfield:\n  - name: X\n    value: 1\npointr: true\n",
			wantErr: `did you mean "pointer"`,
		},
		{
			name: "where.file type mismatch reports decode error",
			loader: func(b []byte) error {
				_, err := NewInstFileRule(b, "r")
				return err
			},
			yaml:    "target: main\nfile: hook.go\npath: example.com/h\nwhere:\n  file:\n    is_test: notabool\n",
			wantErr: "cannot unmarshal",
		},
		{
			name: "unknown key inside WhereDef uses WhereDef candidates",
			loader: func(b []byte) error {
				_, err := NewInstFuncRule(b, "r")
				return err
			},
			yaml:    "target: main\nfunc: Foo\nbefore: B\npath: example.com/h\nwhere:\n  fnc: Foo\n",
			wantErr: `did you mean "func"`,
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

func TestStrictDecodingEdgeInputsAndSuggestName(t *testing.T) {
	_, err := NewInstFuncRule([]byte(""), "empty")
	require.ErrorContains(t, err, "func cannot be empty")

	_, err = NewInstFuncRule([]byte("target: ["), "syntax")
	require.Error(t, err)

	var v any
	err = decodeRuleYAML([]byte("k: v"), &v)
	require.NoError(t, err)
	assert.Contains(t, annotateUnknownField("line 1: field bogus not found in type rule.Unknown"), "Unknown")

	assert.Equal(t, "inject_hooks", suggestName("injectHooks", validModifierStrings()))
	assert.Empty(t, suggestName("", validModifierStrings()))
	assert.Empty(t, suggestName("x", nil))
	assert.Equal(t, 2, levenshtein("", "ab"))
	assert.Equal(t, 2, levenshtein("ab", ""))
}
