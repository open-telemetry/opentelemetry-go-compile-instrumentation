// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package rule

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

func TestNewInstRawRule(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		ruleID  string
		wantErr bool
		check   func(*testing.T, *InstRawRule)
	}{
		{
			name:   "minimal valid rule",
			ruleID: "raw1",
			yaml: `
target: main
func: Bar
raw: println("hi")
`,
			check: func(t *testing.T, r *InstRawRule) {
				assert.Equal(t, "raw1", r.Name)
				assert.Equal(t, "main", r.Target.String())
				assert.Equal(t, "Bar", r.Func)
				assert.Equal(t, `println("hi")`, r.Raw)
			},
		},
		{
			name:   "explicit name is preserved",
			ruleID: "fallback",
			yaml: `
name: explicit
target: main
func: Bar
raw: println()
`,
			check: func(t *testing.T, r *InstRawRule) {
				assert.Equal(t, "explicit", r.Name)
			},
		},
		{
			name:   "valid placement before with pattern",
			ruleID: "raw2",
			yaml: `
target: main
func: Bar
recv: "*Recv"
raw: println()
pattern: "^name := getName\\(\\)$"
placement: before
`,
			check: func(t *testing.T, r *InstRawRule) {
				assert.Equal(t, "*Recv", r.Recv)
				assert.Equal(t, "before", r.Placement)
				assert.Equal(t, `^name := getName\(\)$`, r.Pattern)
			},
		},
		{
			name:   "valid placement after",
			ruleID: "raw3",
			yaml: `
target: main
func: Bar
raw: println()
placement: after
`,
			check: func(t *testing.T, r *InstRawRule) {
				assert.Equal(t, "after", r.Placement)
			},
		},
		{
			name:    "empty raw is rejected",
			ruleID:  "raw4",
			yaml:    "target: main\nfunc: Bar\nraw: \"   \"",
			wantErr: true,
		},
		{
			name:    "missing func is rejected",
			ruleID:  "raw-nofunc",
			yaml:    "target: main\nraw: println()",
			wantErr: true,
		},
		{
			name:    "blank func is rejected",
			ruleID:  "raw-blankfunc",
			yaml:    "target: main\nfunc: \"  \"\nraw: println()",
			wantErr: true,
		},
		{
			name:    "missing raw is rejected",
			ruleID:  "raw5",
			yaml:    "target: main\nfunc: Bar",
			wantErr: true,
		},
		{
			name:    "invalid regex pattern is rejected",
			ruleID:  "raw6",
			yaml:    "target: main\nfunc: Bar\nraw: println()\npattern: \"(unclosed\"",
			wantErr: true,
		},
		{
			name:    "invalid placement value is rejected",
			ruleID:  "raw7",
			yaml:    "target: main\nfunc: Bar\nraw: println()\nplacement: sideways",
			wantErr: true,
		},
		{
			name:    "malformed yaml is rejected",
			ruleID:  "raw8",
			yaml:    "target: main\n  bad: [unterminated",
			wantErr: true,
		},
		{
			name:   "valid raw with template tag",
			ruleID: "templated-raw",
			yaml: `
target: main
func: Bar
raw: "println({{ .FuncArgument 0 }})"
`,
			check: func(t *testing.T, r *InstRawRule) {
				assert.Equal(t, `println({{ .FuncArgument 0 }})`, r.Raw)
			},
		},
		{
			name:    "invalid template syntax in raw is rejected",
			ruleID:  "bad-template-raw",
			yaml:    "target: main\nfunc: Bar\nraw: \"println({{ FuncArgument 0 )\"",
			wantErr: true,
		},
		{
			name:   "rule with exact signature",
			ruleID: "raw-sig",
			yaml: `
target: main
func: Bar
raw: println()
signature:
  args: [context.Context, string]
  returns: [error]
`,
			check: func(t *testing.T, r *InstRawRule) {
				require.NotNil(t, r.Signature)
				assert.Equal(t, []string{"context.Context", "string"}, r.Signature.Args)
				assert.Equal(t, []string{"error"}, r.Signature.Returns)
			},
		},
		{
			name:   "rule with signature_contains",
			ruleID: "raw-sig-contains",
			yaml: `
target: main
func: Bar
raw: println()
signature_contains:
  args: [context.Context]
`,
			check: func(t *testing.T, r *InstRawRule) {
				require.NotNil(t, r.SignatureContains)
				assert.Equal(t, []string{"context.Context"}, r.SignatureContains.Args)
				assert.Nil(t, r.SignatureContains.Returns)
			},
		},
		{
			name:   "rule with result last_result and param",
			ruleID: "raw-scalar-filters",
			yaml: `
target: main
func: Bar
raw: println()
result: error
last_result: error
param: context.Context
`,
			check: func(t *testing.T, r *InstRawRule) {
				assert.Equal(t, "error", r.Result)
				assert.Equal(t, "error", r.LastResult)
				assert.Equal(t, "context.Context", r.Param)
			},
		},
		{
			name:   "valid lang with go prefix",
			ruleID: "raw-lang-go-prefix",
			yaml:   "target: main\nfunc: Bar\nraw: println()\nlang: go1.18",
			check: func(t *testing.T, r *InstRawRule) {
				assert.Equal(t, "go1.18", r.Lang)
			},
		},
		{
			name:   "valid lang normalized without go prefix",
			ruleID: "raw-lang-no-prefix",
			yaml:   "target: main\nfunc: Bar\nraw: println()\nlang: 1.21",
			check: func(t *testing.T, r *InstRawRule) {
				assert.Equal(t, "go1.21", r.Lang)
			},
		},
		{
			name:    "func with a leading space",
			ruleID:  "raw-func-space",
			yaml:    "target: main\nfunc: \" Bar\"\nraw: println()",
			wantErr: true,
		},
		{
			name:    "recv with type parameters",
			ruleID:  "raw-recv-generic",
			yaml:    "target: main\nfunc: Bar\nrecv: \"Pair[K, V]\"\nraw: println()",
			wantErr: true,
		},
		{
			name:    "invalid lang rejected",
			ruleID:  "raw-lang-invalid",
			yaml:    "target: main\nfunc: Bar\nraw: println()\nlang: invalid-version",
			wantErr: true,
		},
		{
			name:    "whitespace lang rejected",
			ruleID:  "raw-lang-whitespace",
			yaml:    "target: main\nfunc: Bar\nraw: println()\nlang: \"   \"",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, err := NewInstRawRule([]byte(tt.yaml), tt.ruleID)
			if tt.wantErr {
				require.Error(t, err)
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

func TestNewInstRawRuleSelectsBySignature(t *testing.T) {
	tests := []struct {
		name         string
		yaml         string
		wantErr      string
		wantDecls    bool
		wantLiterals bool
	}{
		{
			name:         "no func with a signature filter matches declarations and literals",
			yaml:         "target: main\nlast_result: error\nraw: println()",
			wantDecls:    true,
			wantLiterals: true,
		},
		{
			name:         "every signature filter is enough",
			yaml:         "target: main\nsignature: {args: [int]}\nraw: println()",
			wantDecls:    true,
			wantLiterals: true,
		},
		{
			name:         "kind func_literal matches literals only",
			yaml:         "target: main\nkind: func_literal\nsignature_contains: {returns: [error]}\nraw: println()",
			wantLiterals: true,
		},
		{
			name:      "kind func matches declarations only",
			yaml:      "target: main\nkind: func\nparam: string\nraw: println()",
			wantDecls: true,
		},
		{
			name:      "func with kind func matches declarations",
			yaml:      "target: main\nfunc: Bar\nkind: func\nraw: println()",
			wantDecls: true,
		},
		{
			name:      "func never matches literals",
			yaml:      "target: main\nfunc: Bar\nresult: error\nraw: println()",
			wantDecls: true,
		},
		{
			name:    "no func and no signature filter",
			yaml:    "target: main\nraw: println()",
			wantErr: "func cannot be empty unless a signature filter",
		},
		{
			name:    "kind alone is not a signature filter",
			yaml:    "target: main\nkind: func_literal\nraw: println()",
			wantErr: "func cannot be empty unless a signature filter",
		},
		{
			name:    "blank func",
			yaml:    "target: main\nfunc: \"  \"\nresult: error\nraw: println()",
			wantErr: "is not a valid Go identifier",
		},
		{
			name:    "recv without func",
			yaml:    "target: main\nrecv: \"*T\"\nresult: error\nraw: println()",
			wantErr: "recv cannot be set without func",
		},
		{
			name:    "pattern without func",
			yaml:    "target: main\nresult: error\npattern: \"^return\"\nraw: println()",
			wantErr: "pattern cannot be set without func",
		},
		{
			name:    "func_literal with func",
			yaml:    "target: main\nfunc: Bar\nkind: func_literal\nraw: println()",
			wantErr: "cannot be combined with func",
		},
		{
			name:    "unknown kind",
			yaml:    "target: main\nfunc: Bar\nkind: var\nraw: println()",
			wantErr: `invalid kind "var"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, err := NewInstRawRule([]byte(tt.yaml), "rule")
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantDecls, r.MatchesDecls(), "MatchesDecls")
			assert.Equal(t, tt.wantLiterals, r.MatchesLiterals(), "MatchesLiterals")
		})
	}
}

func rawIdentity(t *testing.T, name string, flat map[string]any) string {
	t.Helper()
	data, err := yaml.Marshal(flat)
	require.NoError(t, err)
	r, err := NewInstRawRule(data, name)
	require.NoError(t, err)
	return r.Identity()
}

func TestInstRawRule_Identity(t *testing.T) {
	base := func() map[string]any {
		return map[string]any{"target": "main", "func": "Bar", "raw": `println("hi")`}
	}

	// De-duplication: identical content under different names is one identity.
	dupA := base()
	dupB := base()
	assert.Equal(t, rawIdentity(t, "alpha", dupA), rawIdentity(t, "beta", dupB),
		"identical rule content must share an identity regardless of name")

	// Differing target yields a distinct identity.
	diffTarget := base()
	diffTarget["target"] = "github.com/example/lib"
	assert.NotEqual(t, rawIdentity(t, "r", base()), rawIdentity(t, "r", diffTarget),
		"rules differing only in target must have distinct identities")

	// Differing version yields a distinct identity.
	diffVersion := base()
	diffVersion["version"] = "v1.0.0,v2.0.0"
	assert.NotEqual(t, rawIdentity(t, "r", base()), rawIdentity(t, "r", diffVersion),
		"rules differing only in version must have distinct identities")

	// Differing func yields a distinct identity.
	diffFunc := base()
	diffFunc["func"] = "Baz"
	assert.NotEqual(t, rawIdentity(t, "r", base()), rawIdentity(t, "r", diffFunc),
		"rules differing only in func must have distinct identities")

	// Differing recv yields a distinct identity.
	diffRecv := base()
	diffRecv["recv"] = "*Recv"
	assert.NotEqual(t, rawIdentity(t, "r", base()), rawIdentity(t, "r", diffRecv),
		"rules differing only in recv must have distinct identities")

	// Differing raw yields a distinct identity.
	diffRaw := base()
	diffRaw["raw"] = `println("bye")`
	assert.NotEqual(t, rawIdentity(t, "r", base()), rawIdentity(t, "r", diffRaw),
		"rules differing only in raw must have distinct identities")

	// Differing lang yields a distinct identity.
	diffLang := base()
	diffLang["lang"] = "go1.18"
	assert.NotEqual(t, rawIdentity(t, "r", base()), rawIdentity(t, "r", diffLang),
		"rules differing only in lang must have distinct identities")

	// Differing kind yields a distinct identity.
	diffKind := base()
	diffKind["kind"] = "func"
	assert.NotEqual(t, rawIdentity(t, "r", base()), rawIdentity(t, "r", diffKind),
		"rules differing only in kind must have distinct identities")

	// The length-prefixed encoding must not let field boundaries shift: moving
	// characters from func into recv (same concatenation, different split)
	// must not collide.
	shiftedA := map[string]any{"target": "main", "func": "Foo", "recv": "Bar", "raw": `println("hi")`}
	shiftedB := map[string]any{"target": "main", "func": "FooB", "recv": "ar", "raw": `println("hi")`}
	assert.NotEqual(t, rawIdentity(t, "r", shiftedA), rawIdentity(t, "r", shiftedB),
		"field encoding must be unambiguous across a func/recv boundary shift")

	// Pattern and placement do not affect identity: they govern where the
	// same rendered code is inserted, not what the rule does or what names it
	// generates.
	diffPositional := base()
	diffPositional["pattern"] = "^x := 1$"
	diffPositional["placement"] = "after"
	assert.Equal(t, rawIdentity(t, "r", base()), rawIdentity(t, "r", diffPositional),
		"rules differing only in pattern/placement must share an identity")
}
