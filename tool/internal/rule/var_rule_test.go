// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package rule

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/tool/util"
)

func TestVarGetterName(t *testing.T) {
	assert.Equal(t, "otelcVar_defaultClient", VarGetterName("defaultClient"))
	assert.Equal(t, "otelcVar_mu", VarGetterName("mu"))
	assert.Equal(
		t,
		"gopkg.in/yaml%2ev3.otelcVar_defaultCfg",
		util.LinknameSymbolPrefix("gopkg.in/yaml.v3")+"."+VarGetterName("defaultCfg"),
	)
}

func TestParseFile_ExposeVars_Valid(t *testing.T) {
	yml := `version: "v1.2.0"

expose_http_vars:
  target: net/http
  do:
    - expose_vars:
        names:
          - defaultClient
          - mu
`
	diags := Lint([]byte(yml))
	require.Empty(t, diags)

	doc, err := ParseFile([]byte(yml))
	require.NoError(t, err)
	rules, err := doc.Rules()
	require.NoError(t, err)
	require.Len(t, rules, 1)

	vr, ok := rules[0].(*InstVarRule)
	require.True(t, ok)
	assert.Equal(t, "expose_http_vars", vr.Name)
	assert.Equal(t, "net/http", vr.Target.String())
	assert.Equal(t, []string{"defaultClient", "mu"}, vr.Names)
}

func TestParseFile_ExposeVars_WithWhereFile(t *testing.T) {
	yml := `version: "v1.2.0"

expose_non_test:
  target: example.com/lib
  where:
    file:
      is_test: false
  do:
    - expose_vars:
        names:
          - state
`
	diags := Lint([]byte(yml))
	require.Empty(t, diags)

	doc, err := ParseFile([]byte(yml))
	require.NoError(t, err)
	rules, err := doc.Rules()
	require.NoError(t, err)
	require.Len(t, rules, 1)

	vr, ok := rules[0].(*InstVarRule)
	require.True(t, ok)
	require.NotNil(t, vr.Where)
	require.NotNil(t, vr.Where.File)
	require.NotNil(t, vr.Where.File.IsTest)
	assert.False(t, *vr.Where.File.IsTest)
}

func TestLint_ExposeVars_Invalid(t *testing.T) {
	tests := []struct {
		name    string
		yml     string
		wantMsg string
	}{
		{
			name: "empty names list",
			yml: `version: "v1.2.0"
r:
  target: net/http
  do:
    - expose_vars:
        names: []
`,
			wantMsg: "names cannot be empty",
		},
		{
			name: "blank identifier",
			yml: `version: "v1.2.0"
r:
  target: net/http
  do:
    - expose_vars:
        names:
          - _
`,
			wantMsg: "blank identifier",
		},
		{
			name: "duplicate variable name",
			yml: `version: "v1.2.0"
r:
  target: net/http
  do:
    - expose_vars:
        names:
          - mu
          - mu
`,
			wantMsg: `names entry "mu" is declared more than once`,
		},
		{
			name: "invalid Go identifier",
			yml: `version: "v1.2.0"
r:
  target: net/http
  do:
    - expose_vars:
        names:
          - 123bad
`,
			wantMsg: "not a valid Go identifier",
		},
		{
			name: "Go keyword identifier",
			yml: `version: "v1.2.0"
r:
  target: net/http
  do:
    - expose_vars:
        names:
          - func
`,
			wantMsg: "not a valid Go identifier",
		},
		{
			name: "empty string entry",
			yml: `version: "v1.2.0"
r:
  target: net/http
  do:
    - expose_vars:
        names:
          - ""
`,
			wantMsg: "names[0] cannot be empty",
		},
		{
			name: "names not a list",
			yml: `version: "v1.2.0"
r:
  target: net/http
  do:
    - expose_vars:
        names: mu
`,
			wantMsg: "names must be a list",
		},
		{
			name: "names contains non-string",
			yml: `version: "v1.2.0"
r:
  target: net/http
  do:
    - expose_vars:
        names:
          - 42
`,
			wantMsg: "names[0] must be a string",
		},
		{
			name: "disallowed where point selector",
			yml: `version: "v1.2.0"
r:
  target: net/http
  where:
    func: Get
  do:
    - expose_vars:
        names:
          - defaultClient
`,
			wantMsg: `where.func is not valid with modifier "expose_vars"`,
		},
		{
			name: "disallowed order field",
			yml: `version: "v1.2.0"
r:
  target: net/http
  do:
    - expose_vars:
        order: 1
        names:
          - defaultClient
`,
			wantMsg: `does not accept order`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			diags := Lint([]byte(tt.yml))
			require.NotEmpty(t, diags, "expected lint diagnostic for %s", tt.name)
			var found bool
			for _, d := range diags {
				if strings.Contains(d.Message, tt.wantMsg) {
					found = true
					break
				}
			}
			assert.True(t, found, "expected diagnostic containing %q, got %v", tt.wantMsg, diags)
		})
	}
}

func TestInstVarRule_Clone(t *testing.T) {
	orig := &InstVarRule{
		InstBaseRule: InstBaseRule{Name: "expose"},
		Names:        []string{"mu"},
		ResolvedVars: []ResolvedVar{
			{Name: "mu", Type: "otelcVarImp0.Mutex", Imports: map[string]string{"otelcVarImp0": "sync"}},
		},
	}
	cloned := orig.Clone()
	cloned.Names[0] = "other"
	cloned.ResolvedVars[0].Imports["otelcVarImp0"] = "time"

	assert.Equal(t, []string{"mu"}, orig.Names)
	assert.Equal(t, "sync", orig.ResolvedVars[0].Imports["otelcVarImp0"])
}

func TestInstRuleSet_VarRules(t *testing.T) {
	s1 := NewInstRuleSet("example.com/lib")
	assert.True(t, s1.IsEmpty())

	vr := &InstVarRule{
		InstBaseRule: InstBaseRule{Name: "expose_mu"},
		Names:        []string{"mu"},
	}
	s1.AddVarRule(vr)
	assert.False(t, s1.IsEmpty())

	s2 := NewInstRuleSet("example.com/lib")
	s2.AddVarRule(vr)
	s2.AddVarRule(&InstVarRule{
		InstBaseRule: InstBaseRule{Name: "expose_client"},
		Names:        []string{"defaultClient"},
	})

	s1.Merge(s2)
	require.Len(t, s1.VarRules, 2)

	var seen []string
	for r := range s1.AllRules() {
		seen = append(seen, r.GetName())
	}
	assert.Equal(t, []string{"expose_mu", "expose_client"}, seen)
	assert.Contains(t, s1.String(), "var=")
	assert.NotContains(t, NewInstRuleSet("example.com/empty").String(), "var=")
	assert.NotContains(t, knownYAMLFieldsForType("rule.InstVarRule"), orderField)
}
