// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package rule

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInstRuleSetJSONRoundTripCandidates(t *testing.T) {
	absFile := filepath.Join(t.TempDir(), "handler.go")
	funcRule := &InstFuncRule{
		InstBaseRule: InstBaseRule{
			Name:    "hook-handler",
			Target:  NewTarget("example.com/svc"),
			Version: "v1.0.0,v2.0.0",
		},
		Func:         "Handler",
		Before:       "BeforeHandler",
		Path:         "example.com/hooks",
		ResolvedPath: "/mod/hooks",
	}
	fileRule := &InstFileRule{
		InstBaseRule: InstBaseRule{
			Name:   "add-file",
			Target: NewTarget("example.com/svc"),
		},
		File:         "extra.go",
		Path:         "example.com/hooks",
		ResolvedPath: "/mod/hooks",
	}

	original := NewInstRuleSet("example.com/svc")
	original.PackageName = "svc"
	original.Version = "v1.4.2"
	original.AddFuncRule(absFile, funcRule)
	original.AddFileRule(fileRule)
	original.SetCandidates([]InstRule{funcRule, fileRule})

	raw, err := json.Marshal([]*InstRuleSet{original})
	require.NoError(t, err)

	var decoded []*InstRuleSet
	require.NoError(t, json.Unmarshal(raw, &decoded))
	require.Len(t, decoded, 1)

	got := decoded[0]
	assert.Equal(t, "svc", got.PackageName)
	assert.Equal(t, "example.com/svc", got.ModulePath)
	assert.Equal(t, "v1.4.2", got.Version)
	require.NotNil(t, got.Candidates)
	require.Len(t, got.Candidates.FuncRules, 1)
	require.Len(t, got.Candidates.FileRules, 1)
	assert.Equal(t, "hook-handler", got.Candidates.FuncRules[0].Name)
	assert.Equal(t, "/mod/hooks", got.Candidates.FuncRules[0].ResolvedPath)
	assert.Equal(t, "add-file", got.Candidates.FileRules[0].Name)
	assert.Equal(t, "/mod/hooks", got.Candidates.FileRules[0].ResolvedPath)

	require.Contains(t, got.FuncRules, absFile)
	require.Len(t, got.FuncRules[absFile], 1)
	assert.Equal(t, "hook-handler", got.FuncRules[absFile][0].Name)
	require.Len(t, got.FileRules, 1)
	assert.Equal(t, "add-file", got.FileRules[0].Name)
}

func TestInstRuleSetJSONLegacyWithoutCandidates(t *testing.T) {
	const legacy = `[{
		"package_name":"svc",
		"module_path":"example.com/svc",
		"raw_rules":{},
		"func_rules":{
			"/abs/pkg/handler.go":[{
				"name":"hook-handler",
				"target":"example.com/svc",
				"func":"Handler",
				"before":"BeforeHandler",
				"path":"example.com/hooks",
				"resolved_path":"/mod/hooks"
			}]
		},
		"struct_rules":{},
		"call_rules":{},
		"directive_rules":{},
		"decl_rules":{},
		"file_rules":[]
	}]`

	var decoded []*InstRuleSet
	require.NoError(t, json.Unmarshal([]byte(legacy), &decoded))
	require.Len(t, decoded, 1)
	assert.Empty(t, decoded[0].Version)
	assert.Nil(t, decoded[0].Candidates)
	require.Len(t, decoded[0].AllFuncRules(), 1)
	assert.Equal(t, "hook-handler", decoded[0].AllFuncRules()[0].Name)
}

func TestSetCandidatesEmptyClearsField(t *testing.T) {
	set := NewInstRuleSet("example.com/svc")
	set.SetCandidates([]InstRule{
		&InstFuncRule{
			InstBaseRule: InstBaseRule{
				Name:   "r",
				Target: NewTarget("example.com/svc"),
			},
			Func:   "F",
			Before: "B",
			Path:   "example.com/hooks",
		},
	})
	require.NotNil(t, set.Candidates)

	set.SetCandidates(nil)
	assert.Nil(t, set.Candidates)
}

func TestSetCandidatesLitRule(t *testing.T) {
	litRule := &InstLitRule{
		InstBaseRule: InstBaseRule{
			Name:   "mark-lit",
			Target: NewTarget("example.com/svc"),
		},
		StructLiteral: "net/http.Transport",
		ImportPath:    "net/http",
		TypeName:      "Transport",
		Field:         []*InstLitField{{Name: "Internal", Value: "true"}},
	}

	set := NewInstRuleSet("example.com/svc")
	set.SetCandidates([]InstRule{litRule})

	require.NotNil(t, set.Candidates)
	require.Len(t, set.Candidates.LitRules, 1)
	assert.Equal(t, "mark-lit", set.Candidates.LitRules[0].Name)
	assert.Equal(t, "net/http.Transport", set.Candidates.LitRules[0].StructLiteral)

	raw, err := json.Marshal(set.Candidates)
	require.NoError(t, err)

	var decoded InstRuleCandidates
	require.NoError(t, json.Unmarshal(raw, &decoded))
	require.Len(t, decoded.LitRules, 1)
	assert.Equal(t, "mark-lit", decoded.LitRules[0].Name)
}

func TestSetCandidatesAllRuleTypes(t *testing.T) {
	base := func(name string) InstBaseRule {
		return InstBaseRule{Name: name, Target: NewTarget("example.com/svc")}
	}
	set := NewInstRuleSet("example.com/svc")
	set.SetCandidates([]InstRule{
		&InstRawRule{InstBaseRule: base("raw")},
		&InstFuncRule{InstBaseRule: base("func")},
		&InstStructRule{InstBaseRule: base("struct")},
		&InstCallRule{InstBaseRule: base("call")},
		&InstDirectiveRule{InstBaseRule: base("directive")},
		&InstDeclRule{InstBaseRule: base("decl")},
		&InstLitRule{InstBaseRule: base("lit")},
		&InstFileRule{InstBaseRule: base("file")},
	})

	require.NotNil(t, set.Candidates)
	require.Len(t, set.Candidates.RawRules, 1)
	require.Len(t, set.Candidates.FuncRules, 1)
	require.Len(t, set.Candidates.StructRules, 1)
	require.Len(t, set.Candidates.CallRules, 1)
	require.Len(t, set.Candidates.DirectiveRules, 1)
	require.Len(t, set.Candidates.DeclRules, 1)
	require.Len(t, set.Candidates.LitRules, 1)
	require.Len(t, set.Candidates.FileRules, 1)
	assert.Equal(t, "raw", set.Candidates.RawRules[0].Name)
	assert.Equal(t, "struct", set.Candidates.StructRules[0].Name)
	assert.Equal(t, "call", set.Candidates.CallRules[0].Name)
	assert.Equal(t, "directive", set.Candidates.DirectiveRules[0].Name)
	assert.Equal(t, "decl", set.Candidates.DeclRules[0].Name)
}

func TestInstRuleSetMerge_VersionAndCandidates(t *testing.T) {
	base := func(name string) InstBaseRule {
		return InstBaseRule{Name: name, Target: NewTarget("example.com/svc")}
	}
	dst := NewInstRuleSet("example.com/svc")
	dst.SetCandidates([]InstRule{&InstFuncRule{InstBaseRule: base("first"), Func: "First"}})

	other := NewInstRuleSet("example.com/svc")
	other.Version = "v1.4.2"
	other.SetCandidates([]InstRule{
		&InstFuncRule{InstBaseRule: base("first"), Func: "First"},
		&InstFuncRule{InstBaseRule: base("second"), Func: "Second"},
	})

	dst.Merge(other)

	assert.Equal(t, "v1.4.2", dst.Version)
	require.NotNil(t, dst.Candidates)
	require.Len(t, dst.Candidates.FuncRules, 2)
	assert.Equal(t, "first", dst.Candidates.FuncRules[0].Name)
	assert.Equal(t, "second", dst.Candidates.FuncRules[1].Name)

	// Existing Version is preserved when other has a different or empty Version,
	// and merging a set with nil Candidates preserves dst.Candidates.
	another := NewInstRuleSet("example.com/svc")
	another.Version = "v2.0.0"
	dst.Merge(another)
	assert.Equal(t, "v1.4.2", dst.Version)
	require.Len(t, dst.Candidates.FuncRules, 2)

	// Merging into a set with nil Candidates initializes dst.Candidates.
	emptyDst := NewInstRuleSet("example.com/svc")
	emptyDst.Merge(other)
	require.NotNil(t, emptyDst.Candidates)
	require.Len(t, emptyDst.Candidates.FuncRules, 2)
}

func TestSetCandidates_CopiesFuncAndFileRules(t *testing.T) {
	funcRule := &InstFuncRule{
		InstBaseRule: InstBaseRule{Name: "fn", Target: NewTarget("example.com/svc")},
		Path:         "example.com/hooks",
		ResolvedPath: "/mod/hooks",
	}
	fileRule := &InstFileRule{
		InstBaseRule: InstBaseRule{Name: "file", Target: NewTarget("example.com/svc")},
		Path:         "example.com/hooks",
		ResolvedPath: "/mod/hooks",
	}

	set := NewInstRuleSet("example.com/svc")
	set.SetCandidates([]InstRule{funcRule, fileRule})

	set.Candidates.FuncRules[0].ResolvedPath = ""
	set.Candidates.FileRules[0].ResolvedPath = ""

	assert.Equal(t, "/mod/hooks", funcRule.ResolvedPath)
	assert.Equal(t, "/mod/hooks", fileRule.ResolvedPath)
}
