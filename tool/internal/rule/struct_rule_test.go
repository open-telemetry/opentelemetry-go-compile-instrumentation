// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package rule

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/tool/util"
)

func TestNewInstStructRule(t *testing.T) {
	tests := []struct {
		name        string
		yaml        string
		ruleID      string
		wantErr     bool
		errContains string
		check       func(*testing.T, *InstStructRule)
	}{
		{
			name:   "minimal valid rule",
			ruleID: "struct1",
			yaml: `
target: main
struct: MyStruct
new_field:
  - name: NewField
    type: string
`,
			check: func(t *testing.T, r *InstStructRule) {
				assert.Equal(t, "struct1", r.Name)
				assert.Equal(t, "main", r.Target.String())
				assert.Equal(t, "MyStruct", r.Struct)
				require.Len(t, r.NewField, 1)
				assert.Equal(t, "NewField", r.NewField[0].Name)
				assert.Equal(t, "string", r.NewField[0].Type)
			},
		},
		{
			name:   "explicit name is preserved",
			ruleID: "fallback",
			yaml: `
name: explicit
target: main
struct: MyStruct
`,
			check: func(t *testing.T, r *InstStructRule) {
				assert.Equal(t, "explicit", r.Name)
			},
		},
		{
			name:   "multiple new fields",
			ruleID: "struct2",
			yaml: `
target: main
struct: MyStruct
new_field:
  - name: A
    type: int
  - name: B
    type: bool
`,
			check: func(t *testing.T, r *InstStructRule) {
				require.Len(t, r.NewField, 2)
				assert.Equal(t, "A", r.NewField[0].Name)
				assert.Equal(t, "B", r.NewField[1].Name)
			},
		},
		{
			name:    "empty struct is rejected",
			ruleID:  "struct3",
			yaml:    "target: main\nstruct: \"  \"",
			wantErr: true,
		},
		{
			name:    "missing struct is rejected",
			ruleID:  "struct4",
			yaml:    "target: main",
			wantErr: true,
		},
		{
			name:    "malformed yaml is rejected",
			ruleID:  "struct5",
			yaml:    "target: main\n  bad: [unterminated",
			wantErr: true,
		},
		{
			name:   "null new_field entry is rejected",
			ruleID: "struct_null",
			yaml: `
target: main
struct: MyStruct
new_field:
  - null
`,
			wantErr:     true,
			errContains: "new_field[0] cannot be empty",
		},
		{
			name:   "empty new_field name is rejected",
			ruleID: "struct_empty_name",
			yaml: `
target: main
struct: MyStruct
new_field:
  - name: ""
    type: string
`,
			wantErr:     true,
			errContains: "new_field[0].name cannot be empty",
		},
		{
			name:   "empty new_field type is rejected",
			ruleID: "struct_empty_type",
			yaml: `
target: main
struct: MyStruct
new_field:
  - name: Valid
    type: ""
`,
			wantErr:     true,
			errContains: "new_field[0].type cannot be empty",
		},
		{
			name:   "name with trailing space is rejected",
			ruleID: "struct_name_space",
			yaml: `
target: main
struct: MyStruct
new_field:
  - name: "Existing "
    type: bool
`,
			wantErr:     true,
			errContains: `new_field[0].name "Existing " is not a valid Go identifier`,
		},
		{
			name:   "name with a hyphen is rejected",
			ruleID: "struct_name_hyphen",
			yaml: `
target: main
struct: MyStruct
new_field:
  - name: my-field
    type: bool
`,
			wantErr:     true,
			errContains: `new_field[0].name "my-field" is not a valid Go identifier`,
		},
		{
			name:   "keyword name is rejected",
			ruleID: "struct_name_keyword",
			yaml: `
target: main
struct: MyStruct
new_field:
  - name: type
    type: bool
`,
			wantErr:     true,
			errContains: `new_field[0].name "type" is not a valid Go identifier`,
		},
		{
			name:   "name starting with a digit is rejected",
			ruleID: "struct_name_digit",
			yaml: `
target: main
struct: MyStruct
new_field:
  - name: "1st"
    type: bool
`,
			wantErr:     true,
			errContains: `new_field[0].name "1st" is not a valid Go identifier`,
		},
		{
			name:   "duplicate new_field is rejected",
			ruleID: "struct_dup",
			yaml: `
target: main
struct: MyStruct
new_field:
  - name: A
    type: string
  - name: A
    type: int
`,
			wantErr:     true,
			errContains: `new_field "A" is declared more than once`,
		},
		{
			name:   "duplicate blank new_field is allowed",
			ruleID: "struct_dup_blank",
			yaml: `
target: main
struct: MyStruct
new_field:
  - name: "_"
    type: string
  - name: "_"
    type: int
`,
			check: func(t *testing.T, r *InstStructRule) {
				require.Len(t, r.NewField, 2)
				assert.Equal(t, "_", r.NewField[0].Name)
				assert.Equal(t, "_", r.NewField[1].Name)
			},
		},
		{
			name:   "accessors on a new_field",
			ruleID: "struct_accessors",
			yaml: `
target: main
struct: MyStruct
new_field:
  - name: otelState
    type: any
    accessors: true
  - name: Plain
    type: int
`,
			check: func(t *testing.T, r *InstStructRule) {
				require.Len(t, r.NewField, 2)
				assert.True(t, r.NewField[0].Accessors)
				assert.False(t, r.NewField[1].Accessors, "accessors default to off")
			},
		},
		{
			name:   "accessors on a blank new_field is rejected",
			ruleID: "struct_blank_accessors",
			yaml: `
target: main
struct: MyStruct
new_field:
  - name: "_"
    type: any
    accessors: true
`,
			wantErr:     true,
			errContains: "new_field[0] cannot have accessors",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, err := NewInstStructRule([]byte(tt.yaml), tt.ruleID)
			if tt.wantErr {
				require.Error(t, err)
				if tt.errContains != "" {
					assert.Contains(t, err.Error(), tt.errContains)
				}
				return
			}
			require.NoError(t, err)
			require.NotNil(t, r)
			if tt.check != nil {
				tt.check(t, r)
			}
		})
	}
}

func TestStructFieldAccessorNames(t *testing.T) {
	assert.Equal(t, "otelcGet_Conn_otelState", StructFieldGetterName("Conn", "otelState"))
	assert.Equal(t, "otelcSet_Conn_otelState", StructFieldSetterName("Conn", "otelState"))
}

// The linkname symbols that the docs tell hook authors to write must use the
// escaped package prefix, not the raw import path.
func TestStructFieldAccessorSymbols(t *testing.T) {
	tests := []struct {
		importPath string
		want       string
	}{
		{"example.com/lib", "example.com/lib.otelcGet_Node_otelState"},
		{"gopkg.in/yaml.v3", "gopkg.in/yaml%2ev3.otelcGet_Node_otelState"},
		{"github.com/nats-io/nats.go", "github.com/nats-io/nats%2ego.otelcGet_Node_otelState"},
		{"github.com/nats-io/nats.go/jetstream", "github.com/nats-io/nats.go/jetstream.otelcGet_Node_otelState"},
	}
	for _, tt := range tests {
		t.Run(tt.importPath, func(t *testing.T) {
			got := util.LinknameSymbolPrefix(tt.importPath) + "." + StructFieldGetterName("Node", "otelState")
			assert.Equal(t, tt.want, got)
		})
	}
}
