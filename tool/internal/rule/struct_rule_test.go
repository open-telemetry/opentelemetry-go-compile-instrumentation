// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package rule

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"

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
				assert.Equal(t, NewStructSelector("MyStruct"), r.Struct)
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

func TestNewInstStructRule_PatternSelectors(t *testing.T) {
	tests := []struct {
		name        string
		yaml        string
		wantErr     bool
		errContains string
		check       func(*testing.T, *InstStructRule)
	}{
		{
			name: "exported true only",
			yaml: `
target: example.com/lib
struct:
  exported: true
new_field:
  - name: otelState
    type: any
    accessors: true
`,
			check: func(t *testing.T, r *InstStructRule) {
				assert.True(t, r.Struct.IsPattern())
				assert.False(t, r.Struct.HasImplements())
				assert.False(t, r.HasImplementsFilter())
				require.NotNil(t, r.Struct.Exported)
				assert.True(t, *r.Struct.Exported)
				assert.Equal(t, "{exported=true}", r.Struct.String())
			},
		},
		{
			name: "exported false only",
			yaml: `
target: example.com/lib
struct:
  exported: false
new_field:
  - name: tag
    type: int
`,
			check: func(t *testing.T, r *InstStructRule) {
				assert.True(t, r.Struct.IsPattern())
				require.NotNil(t, r.Struct.Exported)
				assert.False(t, *r.Struct.Exported)
				assert.Equal(t, "{exported=false}", r.Struct.String())
			},
		},
		{
			name: "implements only",
			yaml: `
target: example.com/lib
struct:
  implements: io.Closer
new_field:
  - name: otelState
    type: any
`,
			check: func(t *testing.T, r *InstStructRule) {
				assert.True(t, r.Struct.IsPattern())
				assert.True(t, r.Struct.HasImplements())
				assert.True(t, r.HasImplementsFilter())
				assert.Nil(t, r.Struct.Exported)
				assert.Equal(t, "io.Closer", r.Struct.Implements)
				assert.Equal(t, "{implements=io.Closer}", r.Struct.String())
			},
		},
		{
			name: "exported and implements combined",
			yaml: `
target: example.com/lib
struct:
  exported: true
  implements: io.Closer
new_field:
  - name: otelState
    type: any
    accessors: true
`,
			check: func(t *testing.T, r *InstStructRule) {
				assert.True(t, r.Struct.IsPattern())
				assert.True(t, r.HasImplementsFilter())
				require.NotNil(t, r.Struct.Exported)
				assert.True(t, *r.Struct.Exported)
				assert.Equal(t, "io.Closer", r.Struct.Implements)
				assert.Equal(t, "{exported=true, implements=io.Closer}", r.Struct.String())
			},
		},
		{
			name:        "empty filter map rejected",
			yaml:        "target: example.com/lib\nstruct: {}\n",
			wantErr:     true,
			errContains: "struct filter must specify at least one of exported or implements",
		},
		{
			name:        "unknown filter key with suggestion rejected",
			yaml:        "target: example.com/lib\nstruct:\n  export: true\n",
			wantErr:     true,
			errContains: `did you mean "exported"`,
		},
		{
			name:        "unknown implements typo rejected",
			yaml:        "target: example.com/lib\nstruct:\n  implement: io.Closer\n",
			wantErr:     true,
			errContains: `did you mean "implements"`,
		},
		{
			name:        "unknown filter key without suggestion rejected",
			yaml:        "target: example.com/lib\nstruct:\n  zzzz: true\n",
			wantErr:     true,
			errContains: `unknown field "zzzz" in struct filter`,
		},
		{
			name:        "non-boolean exported rejected",
			yaml:        "target: example.com/lib\nstruct:\n  exported: \"true\"\n",
			wantErr:     true,
			errContains: "struct.exported must be a boolean",
		},
		{
			name:        "non-string implements rejected",
			yaml:        "target: example.com/lib\nstruct:\n  implements: 123\n",
			wantErr:     true,
			errContains: "struct.implements must be a string",
		},
		{
			name:        "empty implements rejected",
			yaml:        "target: example.com/lib\nstruct:\n  exported: true\n  implements: \"  \"\n",
			wantErr:     true,
			errContains: "struct.implements cannot be empty",
		},
		{
			name:        "pointer implements rejected",
			yaml:        "target: example.com/lib\nstruct:\n  implements: \"*io.Closer\"\n",
			wantErr:     true,
			errContains: `struct.implements must name an interface type as [pkg.]Name, got "*io.Closer"`,
		},
		{
			name:        "slice implements rejected",
			yaml:        "target: example.com/lib\nstruct:\n  implements: \"[]error\"\n",
			wantErr:     true,
			errContains: `struct.implements must name an interface type as [pkg.]Name, got "[]error"`,
		},
		{
			name:        "trailing dot implements rejected",
			yaml:        "target: example.com/lib\nstruct:\n  implements: \"io.\"\n",
			wantErr:     true,
			errContains: `struct.implements must name an interface type as [pkg.]Name, got "io."`,
		},
		{
			name:        "leading dot implements rejected",
			yaml:        "target: example.com/lib\nstruct:\n  implements: \".x.Closer\"\n",
			wantErr:     true,
			errContains: `struct.implements must name an interface type as [pkg.]Name, got ".x.Closer"`,
		},
		{
			name:        "bare leading dot implements rejected",
			yaml:        "target: example.com/lib\nstruct:\n  implements: \".Closer\"\n",
			wantErr:     true,
			errContains: `struct.implements must name an interface type as [pkg.]Name, got ".Closer"`,
		},
		{
			name:        "bare keyword implements rejected",
			yaml:        "target: example.com/lib\nstruct:\n  implements: interface\n",
			wantErr:     true,
			errContains: `struct.implements must name an interface type as [pkg.]Name, got "interface"`,
		},
		{
			name:        "double dot implements rejected",
			yaml:        "target: example.com/lib\nstruct:\n  implements: \"pkg..Name\"\n",
			wantErr:     true,
			errContains: `struct.implements must name an interface type as [pkg.]Name, got "pkg..Name"`,
		},
		{
			name:        "interior double dot package implements rejected",
			yaml:        "target: example.com/lib\nstruct:\n  implements: \"example.com/a..b.Closer\"\n",
			wantErr:     true,
			errContains: `struct.implements must name an interface type as [pkg.]Name, got "example.com/a..b.Closer"`,
		},
		{
			name:        "empty path segment implements rejected",
			yaml:        "target: example.com/lib\nstruct:\n  implements: \"example.com/a//b.Closer\"\n",
			wantErr:     true,
			errContains: `struct.implements must name an interface type as [pkg.]Name, got "example.com/a//b.Closer"`,
		},
		{
			name:        "blank identifier implements rejected",
			yaml:        "target: example.com/lib\nstruct:\n  implements: \"_\"\n",
			wantErr:     true,
			errContains: `struct.implements must name an interface type as [pkg.]Name, got "_"`,
		},
		{
			name:        "invalid character in package path rejected",
			yaml:        "target: example.com/lib\nstruct:\n  implements: \"example.com/a*b.Closer\"\n",
			wantErr:     true,
			errContains: `struct.implements must name an interface type as [pkg.]Name, got "example.com/a*b.Closer"`,
		},
		{
			name: "tilde and plus module paths allowed in implements",
			yaml: `
target: example.com/lib
struct:
  implements: git.sr.ht/~user/pkg+v2.Closer
new_field:
  - name: otelState
    type: any
`,
			check: func(t *testing.T, r *InstStructRule) {
				assert.Equal(t, "git.sr.ht/~user/pkg+v2.Closer", r.Struct.Implements)
			},
		},
		{
			name: "dot-containing yaml.v3 package path allowed",
			yaml: `
target: example.com/lib
struct:
  implements: gopkg.in/yaml.v3.Unmarshaler
new_field:
  - name: otelState
    type: any
`,
			check: func(t *testing.T, r *InstStructRule) {
				assert.Equal(t, "gopkg.in/yaml.v3.Unmarshaler", r.Struct.Implements)
			},
		},
		{
			name: "dot-containing nats.go package path allowed",
			yaml: `
target: example.com/lib
struct:
  implements: github.com/nats-io/nats.go.Msg
new_field:
  - name: otelState
    type: any
`,
			check: func(t *testing.T, r *InstStructRule) {
				assert.Equal(t, "github.com/nats-io/nats.go.Msg", r.Struct.Implements)
			},
		},
		{
			name: "whitespace-padded implements trimmed",
			yaml: `
target: example.com/lib
struct:
  implements: " io.Closer "
new_field:
  - name: otelState
    type: any
`,
			check: func(t *testing.T, r *InstStructRule) {
				assert.Equal(t, "io.Closer", r.Struct.Implements)
			},
		},
		{
			name:        "sequence struct selector rejected",
			yaml:        "target: example.com/lib\nstruct: [Conn, Pool]\n",
			wantErr:     true,
			errContains: "struct must be a string or a filter map",
		},
		{
			name:        "boolean struct selector rejected",
			yaml:        "target: example.com/lib\nstruct: true\n",
			wantErr:     true,
			errContains: "struct must be a string or a filter map",
		},
		{
			name: "required with implements rejected",
			yaml: `
target: example.com/lib
required: true
struct:
  implements: io.Closer
new_field:
  - name: otelState
    type: any
`,
			wantErr:     true,
			errContains: "required cannot be combined with struct.implements selector",
		},
		{
			name: "required false with implements allowed",
			yaml: `
target: example.com/lib
required: false
struct:
  implements: io.Closer
new_field:
  - name: otelState
    type: any
`,
		},
		{
			name: "required with exported only allowed",
			yaml: `
target: example.com/lib
required: true
struct:
  exported: true
new_field:
  - name: otelState
    type: any
`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, err := NewInstStructRule([]byte(tt.yaml), "pattern_rule")
			if tt.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.errContains)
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

func TestStructSelector_StructuredParseAndJSONRoundTrip(t *testing.T) {
	yamlContent := `version: "v1.2.0"

exact_conn:
  target: example.com/lib
  where:
    struct: Conn
  do:
    - add_struct_fields:
        new_field:
          - name: otelState
            type: any

pattern_closers:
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
`
	doc, err := ParseFile([]byte(yamlContent))
	require.NoError(t, err)
	rules, err := doc.Rules()
	require.NoError(t, err)
	require.Len(t, rules, 3)

	for _, r := range rules {
		sr, ok := r.(*InstStructRule)
		require.True(t, ok)
		encoded, marshalErr := json.Marshal(sr)
		require.NoError(t, marshalErr)
		var decoded InstStructRule
		require.NoError(t, json.Unmarshal(encoded, &decoded))
		assert.Equal(t, sr.Struct, decoded.Struct)
		if sr.Name == "exact_conn" {
			assert.Contains(t, string(encoded), `"struct":"Conn"`)
		}
		if sr.Name == "unexported_structs" {
			assert.Contains(t, string(encoded), `"struct":{"exported":false}`)
		}
	}

	conflict := StructSelector{Name: "Conn", Exported: new(true)}
	require.ErrorContains(t,
		conflict.Validate(),
		"cannot set both an exact name and filter fields",
	)

	for _, badJSON := range []string{
		`{}`, `[]`, `123`, `{"exported":"yes"}`, `{"exported":null}`,
		`{"implements":""}`, `{"implements":null}`, `{"export":true}`,
	} {
		var s StructSelector
		require.Error(t, json.Unmarshal([]byte(badJSON), &s), "bad json: %s", badJSON)
	}

	for range 20 {
		var s StructSelector
		unmarshalErr := json.Unmarshal([]byte(`{"zeta":true,"alpha":true}`), &s)
		require.ErrorContains(t, unmarshalErr, `unknown field "alpha"`)
	}

	t.Run("JSON whitespace-padded implements trimmed", func(t *testing.T) {
		var s StructSelector
		require.NoError(t, json.Unmarshal([]byte(`{"implements":" io.Closer "}`), &s))
		assert.Equal(t, StructSelector{Implements: "io.Closer"}, s)
	})

	t.Run("YAML round-trip", func(t *testing.T) {
		t.Run("exact name", func(t *testing.T) {
			in := StructSelector{Name: "Conn"}
			raw, marshalErr := yaml.Marshal(in)
			require.NoError(t, marshalErr)
			assert.Equal(t, "Conn\n", string(raw))

			var out StructSelector
			require.NoError(t, yaml.Unmarshal(raw, &out))
			assert.Equal(t, in, out)
		})

		t.Run("pattern", func(t *testing.T) {
			in := StructSelector{Exported: new(true), Implements: "io.Closer"}
			raw, marshalErr := yaml.Marshal(in)
			require.NoError(t, marshalErr)
			assert.Equal(t, "exported: true\nimplements: io.Closer\n", string(raw))

			var out StructSelector
			require.NoError(t, yaml.Unmarshal(raw, &out))
			assert.Equal(t, in, out)
		})
	})
}

func TestStructSelector_HelpersAndDecodeEdges(t *testing.T) {
	t.Run("IsZero", func(t *testing.T) {
		var zero StructSelector
		assert.True(t, zero.IsZero())
		assert.True(t, (&StructSelector{Name: "  "}).IsZero())
		assert.False(t, (&StructSelector{Name: "Conn"}).IsZero())
		assert.False(t, (&StructSelector{Exported: new(false)}).IsZero())
		assert.False(t, (&StructSelector{Implements: "io.Closer"}).IsZero())
	})

	t.Run("String", func(t *testing.T) {
		assert.Equal(t, "Conn", (&StructSelector{Name: "Conn"}).String())
		assert.Equal(t, "{exported=true}", (&StructSelector{Exported: new(true)}).String())
		assert.Equal(t, "{implements=io.Closer}", (&StructSelector{Implements: "io.Closer"}).String())
		assert.Equal(t,
			"{exported=false, implements=io.Closer}",
			(&StructSelector{Exported: new(false), Implements: "io.Closer"}).String(),
		)
	})

	t.Run("null decodes to the zero selector", func(t *testing.T) {
		s := StructSelector{Name: "stale"}
		node := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!null"}
		require.NoError(t, s.UnmarshalYAML(node))
		assert.True(t, s.IsZero())

		s = StructSelector{Name: "stale"}
		require.NoError(t, json.Unmarshal([]byte("null"), &s))
		assert.True(t, s.IsZero())
	})

	t.Run("YAML error paths", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			content string
			want    string
		}{
			{"number scalar", "42", "struct must be a string or a filter map"},
			{"sequence", "[a, b]", "struct must be a string or a filter map"},
			{"empty filter", "{}", "struct filter must specify at least one of"},
			{"non-string key", "1: true", "struct filter keys must be strings"},
			{"duplicate key", "exported: true\nexported: false", "duplicate key"},
			{"exported not bool", `exported: "true"`, "struct.exported must be a boolean"},
			{"implements not string", "implements: 3", "struct.implements must be a string"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var s StructSelector
				err := yaml.Unmarshal([]byte(tc.content), &s)
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.want)
			})
		}
	})

	t.Run("JSON error paths", func(t *testing.T) {
		var s StructSelector
		err := json.Unmarshal([]byte(`{"implements":1}`), &s)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "struct.implements must be a string")
	})
}
