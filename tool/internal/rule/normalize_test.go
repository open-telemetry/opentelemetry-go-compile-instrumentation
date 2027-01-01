// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package rule_test

import (
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"go.opentelemetry.io/otelc/tool/internal/rule"
)

func TestNormalize(t *testing.T) {
	tests := []struct {
		name   string
		fields map[string]any
		want   []map[string]any
	}{
		{
			name: "passthrough no where no do",
			fields: map[string]any{
				"target": "database/sql",
				"func":   "Open",
			},
			want: []map[string]any{
				{
					"target": "database/sql",
					"func":   "Open",
				},
			},
		},
		{
			name: "where hoisting func",
			fields: map[string]any{
				"target": "database/sql",
				"where": map[string]any{
					"func": "Open",
				},
				"do": map[string]any{
					"inject_hooks": map[string]any{
						"before": "BeforeOpen",
					},
				},
			},
			want: []map[string]any{
				{
					"target": "database/sql",
					"func":   "Open",
					"before": "BeforeOpen",
				},
			},
		},
		{
			name: "where with recv",
			fields: map[string]any{
				"target": "database/sql",
				"where": map[string]any{
					"func": "Open",
					"recv": "*DB",
				},
				"do": map[string]any{
					"inject_hooks": map[string]any{
						"before": "BeforeOpen",
					},
				},
			},
			want: []map[string]any{
				{
					"target": "database/sql",
					"func":   "Open",
					"recv":   "*DB",
					"before": "BeforeOpen",
				},
			},
		},
		{
			name: "where hoisting method_call",
			fields: map[string]any{
				"target": "$root",
				"where": map[string]any{
					"method_call": "go.uber.org/zap.Logger.Info",
				},
				"do": map[string]any{
					"wrap_call": map[string]any{
						"replace": "tracedInfo({{ . }})",
					},
				},
			},
			want: []map[string]any{
				{
					"target":      "$root",
					"method_call": "go.uber.org/zap.Logger.Info",
					"replace":     "tracedInfo({{ . }})",
				},
			},
		},
		{
			name: "where hoists func signature selectors",
			fields: map[string]any{
				"target": "database/sql",
				"where": map[string]any{
					"func": "Open",
					"signature": map[string]any{
						"args": []any{"context.Context"},
					},
					"signature_contains": map[string]any{
						"returns": []any{"error"},
					},
					"result":                 "io.Reader",
					"last_result":            "error",
					"param":                  "context.Context",
					"param_implements":       "context.Context",
					"result_implements":      "io.Reader",
					"last_result_implements": "error",
				},
				"do": map[string]any{
					"inject_hooks": map[string]any{
						"before": "BeforeOpen",
						"path":   "example.com/hooks",
					},
				},
			},
			want: []map[string]any{
				{
					"target": "database/sql",
					"func":   "Open",
					"signature": map[string]any{
						"args": []any{"context.Context"},
					},
					"signature_contains": map[string]any{
						"returns": []any{"error"},
					},
					"result":                 "io.Reader",
					"last_result":            "error",
					"param":                  "context.Context",
					"param_implements":       "context.Context",
					"result_implements":      "io.Reader",
					"last_result_implements": "error",
					"before":                 "BeforeOpen",
					"path":                   "example.com/hooks",
				},
			},
		},
		{
			name: "where.file preserved nested",
			fields: map[string]any{
				"target": "database/sql",
				"where": map[string]any{
					"func": "Open",
					"file": map[string]any{
						"has_func": "init",
					},
				},
				"do": map[string]any{
					"inject_hooks": map[string]any{
						"before": "BeforeOpen",
					},
				},
			},
			want: []map[string]any{
				{
					"target": "database/sql",
					"func":   "Open",
					"where": map[string]any{
						"file": map[string]any{
							"has_func": "init",
						},
					},
					"before": "BeforeOpen",
				},
			},
		},
		{
			name: "where.file with has_recv",
			fields: map[string]any{
				"target": "database/sql",
				"where": map[string]any{
					"func": "Open",
					"file": map[string]any{
						"has_func": "init",
						"has_recv": "*DB",
					},
				},
				"do": map[string]any{
					"inject_hooks": map[string]any{
						"before": "BeforeOpen",
					},
				},
			},
			want: []map[string]any{
				{
					"target": "database/sql",
					"func":   "Open",
					"where": map[string]any{
						"file": map[string]any{
							"has_func": "init",
							"has_recv": "*DB",
						},
					},
					"before": "BeforeOpen",
				},
			},
		},
		{
			name: "where all-of preserved nested",
			fields: map[string]any{
				"target": "database/sql",
				"where": map[string]any{
					"all-of": []any{
						map[string]any{"func": "Open"},
						map[string]any{"func": "Close"},
					},
				},
				"do": map[string]any{
					"inject_hooks": map[string]any{
						"before": "BeforeOpen",
					},
				},
			},
			want: []map[string]any{
				{
					"target": "database/sql",
					"where": map[string]any{
						"all-of": []any{
							map[string]any{"func": "Open"},
							map[string]any{"func": "Close"},
						},
					},
					"before": "BeforeOpen",
				},
			},
		},
		{
			name: "do single modifier as map",
			fields: map[string]any{
				"target": "database/sql",
				"where": map[string]any{
					"func": "Open",
				},
				"do": map[string]any{
					"inject_hooks": map[string]any{
						"before": "BeforeOpen",
						"path":   "github.com/example/sql",
					},
				},
			},
			want: []map[string]any{
				{
					"target": "database/sql",
					"func":   "Open",
					"before": "BeforeOpen",
					"path":   "github.com/example/sql",
				},
			},
		},
		{
			name: "do sequence with multiple modifiers",
			fields: map[string]any{
				"target": "database/sql",
				"where": map[string]any{
					"func": "Open",
				},
				"do": []any{
					map[string]any{
						"inject_hooks": map[string]any{
							"before": "BeforeOpen",
						},
					},
					map[string]any{
						"wrap_call": map[string]any{
							"call": "OpenWrapper",
						},
					},
				},
			},
			want: []map[string]any{
				{
					"target": "database/sql",
					"func":   "Open",
					"before": "BeforeOpen",
				},
				{
					"target": "database/sql",
					"func":   "Open",
					"call":   "OpenWrapper",
				},
			},
		},
		{
			name: "where one-of with two func alternatives",
			fields: map[string]any{
				"target": "database/sql",
				"where": map[string]any{
					"one-of": []any{
						map[string]any{"func": "Open"},
						map[string]any{"func": "OpenDB"},
					},
				},
				"do": map[string]any{
					"inject_hooks": map[string]any{
						"before": "BeforeOpen",
					},
				},
			},
			want: []map[string]any{
				{
					"target": "database/sql",
					"func":   "Open",
					"before": "BeforeOpen",
				},
				{
					"target": "database/sql",
					"func":   "OpenDB",
					"before": "BeforeOpen",
				},
			},
		},
		{
			name: "where one-of with two function_call alternatives",
			fields: map[string]any{
				"target": "main",
				"where": map[string]any{
					"one-of": []any{
						map[string]any{"function_call": "net/http.Get"},
						map[string]any{"function_call": "net/http.Head"},
					},
				},
				"do": map[string]any{
					"wrap_call": map[string]any{
						"replace": "traced({{ . }})",
					},
				},
			},
			want: []map[string]any{
				{
					"target":        "main",
					"function_call": "net/http.Get",
					"replace":       "traced({{ . }})",
				},
				{
					"target":        "main",
					"function_call": "net/http.Head",
					"replace":       "traced({{ . }})",
				},
			},
		},
		{
			name: "where one-of copies sibling selectors into every alternative",
			fields: map[string]any{
				"target": "database/sql",
				"where": map[string]any{
					"recv": "*DB",
					"file": map[string]any{
						"has_func": "init",
					},
					"one-of": []any{
						map[string]any{"func": "Query"},
						map[string]any{"func": "Exec"},
					},
				},
				"do": map[string]any{
					"inject_hooks": map[string]any{
						"before": "BeforeQuery",
					},
				},
			},
			want: []map[string]any{
				{
					"target": "database/sql",
					"func":   "Query",
					"recv":   "*DB",
					"where": map[string]any{
						"file": map[string]any{
							"has_func": "init",
						},
					},
					"before": "BeforeQuery",
				},
				{
					"target": "database/sql",
					"func":   "Exec",
					"recv":   "*DB",
					"where": map[string]any{
						"file": map[string]any{
							"has_func": "init",
						},
					},
					"before": "BeforeQuery",
				},
			},
		},
		{
			name: "where one-of times do sequence orders by alternative then modifier",
			fields: map[string]any{
				"target": "database/sql",
				"where": map[string]any{
					"one-of": []any{
						map[string]any{"func": "Open"},
						map[string]any{"func": "OpenDB"},
					},
				},
				"do": []any{
					map[string]any{
						"inject_hooks": map[string]any{
							"before": "BeforeOpen",
						},
					},
					map[string]any{
						"inject_code": map[string]any{
							"raw": "_ = 1",
						},
					},
				},
			},
			want: []map[string]any{
				{
					"target": "database/sql",
					"func":   "Open",
					"before": "BeforeOpen",
				},
				{
					"target": "database/sql",
					"func":   "Open",
					"raw":    "_ = 1",
				},
				{
					"target": "database/sql",
					"func":   "OpenDB",
					"before": "BeforeOpen",
				},
				{
					"target": "database/sql",
					"func":   "OpenDB",
					"raw":    "_ = 1",
				},
			},
		},
		{
			name: "where one-of with method_call alternatives",
			fields: map[string]any{
				"target": "$root",
				"where": map[string]any{
					"one-of": []any{
						map[string]any{"method_call": "go.uber.org/zap.*Logger.Debug"},
						map[string]any{"method_call": "go.uber.org/zap.*Logger.Info"},
					},
				},
				"do": map[string]any{
					"wrap_call": map[string]any{
						"replace": "{{ .CallReceiver }}.With(fields...).{{ .CallMethodName }}({{ .CallArguments }})",
					},
				},
			},
			want: []map[string]any{
				{
					"target":      "$root",
					"method_call": "go.uber.org/zap.*Logger.Debug",
					"replace":     "{{ .CallReceiver }}.With(fields...).{{ .CallMethodName }}({{ .CallArguments }})",
				},
				{
					"target":      "$root",
					"method_call": "go.uber.org/zap.*Logger.Info",
					"replace":     "{{ .CallReceiver }}.With(fields...).{{ .CallMethodName }}({{ .CallArguments }})",
				},
			},
		},
		{
			name: "where one-of with struct_literal alternatives and sibling file filter",
			fields: map[string]any{
				"target": "$root",
				"where": map[string]any{
					"file": map[string]any{
						"is_test": false,
					},
					"one-of": []any{
						map[string]any{"struct_literal": "net/http.Client"},
						map[string]any{"struct_literal": "net/http.Transport"},
					},
				},
				"do": map[string]any{
					"wrap_literal": map[string]any{
						"pointer": "wrap({{ . }})",
					},
				},
			},
			want: []map[string]any{
				{
					"target":         "$root",
					"struct_literal": "net/http.Client",
					"where": map[string]any{
						"file": map[string]any{
							"is_test": false,
						},
					},
					"pointer": "wrap({{ . }})",
				},
				{
					"target":         "$root",
					"struct_literal": "net/http.Transport",
					"where": map[string]any{
						"file": map[string]any{
							"is_test": false,
						},
					},
					"pointer": "wrap({{ . }})",
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := rule.Normalize(tt.fields)
			if err != nil {
				t.Fatalf("Normalize(%v) error = %v, want nil", tt.fields, err)
			}
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("Normalize(%v) mismatch (-want +got):\n%s", tt.fields, diff)
			}
		})
	}
}

func TestNormalize_Errors(t *testing.T) {
	tests := []struct {
		name   string
		fields map[string]any
	}{
		{
			name: "where not a map",
			fields: map[string]any{
				"target": "database/sql",
				"where":  "not-a-map",
				"do": map[string]any{
					"inject_hooks": map[string]any{
						"before": "BeforeOpen",
					},
				},
			},
		},
		{
			name: "do not map or sequence",
			fields: map[string]any{
				"target": "database/sql",
				"where": map[string]any{
					"func": "Open",
				},
				"do": 42,
			},
		},
		{
			name: "do modifier payload not a map",
			fields: map[string]any{
				"target": "database/sql",
				"where": map[string]any{
					"func": "Open",
				},
				"do": map[string]any{
					"inject_hooks": "not-a-map",
				},
			},
		},
		{
			name: "where missing do",
			fields: map[string]any{
				"target": "database/sql",
				"where": map[string]any{
					"func": "Open",
				},
			},
		},
		{
			name: "target inside where rejected",
			fields: map[string]any{
				"where": map[string]any{
					"target": "database/sql",
					"func":   "Open",
				},
				"do": map[string]any{
					"inject_hooks": map[string]any{
						"before": "BeforeOpen",
					},
				},
			},
		},
		{
			name: "version inside where rejected",
			fields: map[string]any{
				"target": "database/sql",
				"where": map[string]any{
					"version": "v1.0.0",
					"func":    "Open",
				},
				"do": map[string]any{
					"inject_hooks": map[string]any{
						"before": "BeforeOpen",
					},
				},
			},
		},
		{
			name: "unsupported where key",
			fields: map[string]any{
				"target": "database/sql",
				"where": map[string]any{
					"bogus": "value",
				},
				"do": map[string]any{
					"inject_hooks": map[string]any{
						"before": "BeforeOpen",
					},
				},
			},
		},
		{
			name: "where.file not a map",
			fields: map[string]any{
				"target": "database/sql",
				"where": map[string]any{
					"file": "not-a-map",
				},
				"do": map[string]any{
					"inject_hooks": map[string]any{
						"before": "BeforeOpen",
					},
				},
			},
		},
		{
			name: "do sequence with empty list",
			fields: map[string]any{
				"target": "database/sql",
				"where": map[string]any{
					"func": "Open",
				},
				"do": []any{},
			},
		},
		{
			name: "do sequence item not a single-key map",
			fields: map[string]any{
				"target": "database/sql",
				"where": map[string]any{
					"func": "Open",
				},
				"do": []any{
					map[string]any{
						"inject_hooks": map[string]any{"before": "X"},
						"wrap_call":    map[string]any{"call": "Y"},
					},
				},
			},
		},
		{
			name: "unsupported do modifier map form",
			fields: map[string]any{
				"target": "database/sql",
				"where": map[string]any{
					"func": "Open",
				},
				"do": map[string]any{
					"inject_hook": map[string]any{
						"before": "BeforeOpen",
					},
				},
			},
		},
		{
			name: "unsupported do modifier sequence form",
			fields: map[string]any{
				"target": "database/sql",
				"where": map[string]any{
					"func": "Open",
				},
				"do": []any{
					map[string]any{
						"raw_inject": map[string]any{
							"raw": "_ = 1",
						},
					},
				},
			},
		},
		{
			name: "where one-of not a list",
			fields: map[string]any{
				"target": "database/sql",
				"where": map[string]any{
					"one-of": map[string]any{"func": "Open"},
				},
				"do": map[string]any{
					"inject_hooks": map[string]any{
						"before": "BeforeOpen",
					},
				},
			},
		},
		{
			name: "where one-of empty list",
			fields: map[string]any{
				"target": "database/sql",
				"where": map[string]any{
					"one-of": []any{},
				},
				"do": map[string]any{
					"inject_hooks": map[string]any{
						"before": "BeforeOpen",
					},
				},
			},
		},
		{
			name: "where one-of item not a map",
			fields: map[string]any{
				"target": "database/sql",
				"where": map[string]any{
					"one-of": []any{
						map[string]any{"func": "Open"},
						"OpenDB",
					},
				},
				"do": map[string]any{
					"inject_hooks": map[string]any{
						"before": "BeforeOpen",
					},
				},
			},
		},
		{
			name: "where one-of item with no selector",
			fields: map[string]any{
				"target": "database/sql",
				"where": map[string]any{
					"one-of": []any{
						map[string]any{"func": "Open"},
						map[string]any{},
					},
				},
				"do": map[string]any{
					"inject_hooks": map[string]any{
						"before": "BeforeOpen",
					},
				},
			},
		},
		{
			name: "where one-of item with more than one selector",
			fields: map[string]any{
				"target": "database/sql",
				"where": map[string]any{
					"one-of": []any{
						map[string]any{"func": "Open", "function_call": "net/http.Get"},
					},
				},
				"do": map[string]any{
					"inject_hooks": map[string]any{
						"before": "BeforeOpen",
					},
				},
			},
		},
		{
			name: "where one-of item with unsupported selector",
			fields: map[string]any{
				"target": "database/sql",
				"where": map[string]any{
					"one-of": []any{
						map[string]any{"struct": "DB"},
					},
				},
				"do": map[string]any{
					"add_struct_fields": map[string]any{
						"fields": []any{},
					},
				},
			},
		},
		{
			name: "where func next to one-of",
			fields: map[string]any{
				"target": "database/sql",
				"where": map[string]any{
					"func": "Open",
					"one-of": []any{
						map[string]any{"func": "OpenDB"},
					},
				},
				"do": map[string]any{
					"inject_hooks": map[string]any{
						"before": "BeforeOpen",
					},
				},
			},
		},
		{
			name: "where function_call next to one-of",
			fields: map[string]any{
				"target": "main",
				"where": map[string]any{
					"function_call": "net/http.Get",
					"one-of": []any{
						map[string]any{"function_call": "net/http.Post"},
					},
				},
				"do": map[string]any{
					"wrap_call": map[string]any{
						"replace": "traced({{ . }})",
					},
				},
			},
		},
		{
			name: "where method_call next to one-of",
			fields: map[string]any{
				"target": "main",
				"where": map[string]any{
					"method_call": "go.uber.org/zap.*Logger.Info",
					"one-of": []any{
						map[string]any{"method_call": "go.uber.org/zap.*Logger.Warn"},
					},
				},
				"do": map[string]any{
					"wrap_call": map[string]any{
						"replace": "traced({{ . }})",
					},
				},
			},
		},
		{
			name: "where struct_literal next to one-of",
			fields: map[string]any{
				"target": "main",
				"where": map[string]any{
					"struct_literal": "net/http.Client",
					"one-of": []any{
						map[string]any{"struct_literal": "net/http.Transport"},
					},
				},
				"do": map[string]any{
					"wrap_literal": map[string]any{
						"pointer": "wrap({{ . }})",
					},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := rule.Normalize(tt.fields); err == nil {
				t.Fatalf("Normalize(%v) error = nil, want error", tt.fields)
			}
		})
	}
}

func TestNormalize_ErrorsIncludeSuggestions(t *testing.T) {
	_, err := rule.Normalize(map[string]any{
		"target": "database/sql",
		"where": map[string]any{
			"fnc": "Open",
		},
		"do": map[string]any{
			"inject_hooks": map[string]any{
				"before": "BeforeOpen",
			},
		},
	})
	if err == nil || !strings.Contains(err.Error(), `unsupported where key "fnc"`) ||
		!strings.Contains(err.Error(), `did you mean "func"`) {
		t.Fatalf("got error %v, want suggestion for func", err)
	}

	_, err = rule.Normalize(map[string]any{
		"target": "database/sql",
		"where": map[string]any{
			"func": "Open",
		},
		"do": map[string]any{
			"inject_hook": map[string]any{
				"before": "BeforeOpen",
			},
		},
	})
	if err == nil || !strings.Contains(err.Error(), `unsupported modifier "inject_hook"`) ||
		!strings.Contains(err.Error(), `did you mean "inject_hooks"`) {
		t.Fatalf("got error %v, want suggestion for inject_hooks", err)
	}

	_, err = rule.Normalize(map[string]any{
		"target": "database/sql",
		"where": map[string]any{
			"func": "Open",
		},
		"do": []any{
			map[string]any{
				"inject_hook": map[string]any{"before": "BeforeOpen"},
			},
		},
	})
	if err == nil || !strings.Contains(err.Error(), `did you mean "inject_hooks"`) {
		t.Fatalf("got error %v, want do[0] suggestion for inject_hooks", err)
	}
}

func TestNormalizePreservesAllowPreInit(t *testing.T) {
	got, err := rule.Normalize(map[string]any{
		"target": "example.com/pkg",
		"where":  map[string]any{"func": "New"},
		"do": []any{
			map[string]any{"inject_hooks": map[string]any{
				"before":         "BeforeNew",
				"path":           "example.com/hooks",
				"allow_pre_init": true,
			}},
		},
	})
	if err != nil {
		t.Fatalf("Normalize() error = %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("Normalize() returned %d rules, want 1", len(got))
	}
	if got[0]["allow_pre_init"] != true {
		t.Fatalf("allow_pre_init = %v, want true", got[0]["allow_pre_init"])
	}
}
