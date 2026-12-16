// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package rule

import (
	"go/token"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/util"
)

// FuncSignature specifies the argument and result types used by signature
// sub-filters on InstFuncRule.  Each entry is a type name string in the form
// accepted by the type-name parser (e.g. "error", "context.Context",
// "*http.Request").  For exact matching (signature), the i-th entry is
// compared to the i-th field in order.  For contains matching
// (signature_contains), each entry is checked for presence anywhere in the
// corresponding list.
type FuncSignature struct {
	Args    []string `json:"args,omitempty"    yaml:"args"`
	Returns []string `json:"returns,omitempty" yaml:"returns"`
}

// InstFuncRule represents a rule that guides hook function injection into
// appropriate target function locations. For example, if we want to inject
// custom Foo function at the entry of target function Bar, we can define a rule:
//
//	rule:
//		name: "newrule"
//		target: "main"
//		func: "Bar"
//		recv: "*RecvType"
//		before: "Foo"
//		path: "github.com/foo/bar/hook_rule"
//
// Optional signature sub-filters narrow matching beyond name and receiver:
//
//	signature:
//	  args: [context.Context, string]
//	  returns: [error]
//	signature_contains:
//	  args: [context.Context]
//	result: error
//	last_result: error
//	param: context.Context
//
// The *_implements sub-filters match a type that is the named interface or
// implements it. They need type information, so the setup phase ignores them
// and the instrument phase checks them:
//
//	param_implements: context.Context
//	result_implements: error
//	last_result_implements: error
type InstFuncRule struct {
	InstBaseRule `yaml:",inline"`

	Func              string         `json:"func"                         yaml:"func"`
	Recv              string         `json:"recv"                         yaml:"recv"`
	Before            string         `json:"before"                       yaml:"before"`
	After             string         `json:"after"                        yaml:"after"`
	Path              string         `json:"path"                         yaml:"path"`
	ResolvedPath      string         `json:"resolved_path"                yaml:"-"` // local dir Path resolves to
	Signature         *FuncSignature `json:"signature,omitempty"          yaml:"signature"`
	SignatureContains *FuncSignature `json:"signature_contains,omitempty" yaml:"signature_contains"`
	Result            string         `json:"result,omitempty"             yaml:"result"`
	LastResult        string         `json:"last_result,omitempty"        yaml:"last_result"`
	Param             string         `json:"param,omitempty"              yaml:"param"`

	ParamImplements      string `json:"param_implements,omitempty"       yaml:"param_implements"`
	ResultImplements     string `json:"result_implements,omitempty"      yaml:"result_implements"`
	LastResultImplements string `json:"last_result_implements,omitempty" yaml:"last_result_implements"`

	// Instance tells apart the init functions of one package that the rule instruments.
	Instance int `json:"-" yaml:"-"`
}

type funcWhere struct {
	Func                 string         `yaml:"func"`
	Recv                 string         `yaml:"recv"`
	Signature            *FuncSignature `yaml:"signature"`
	SignatureContains    *FuncSignature `yaml:"signature_contains"`
	Result               string         `yaml:"result"`
	LastResult           string         `yaml:"last_result"`
	Param                string         `yaml:"param"`
	ParamImplements      string         `yaml:"param_implements"`
	ResultImplements     string         `yaml:"result_implements"`
	LastResultImplements string         `yaml:"last_result_implements"`
}

// NewInstFuncRule constructs and validates an InstFuncRule from the shared
// base metadata, the rule's where selectors, and the inject_hooks payload.
func NewInstFuncRule(base InstBaseRule, where *yaml.Node, action *HookAction) (*InstFuncRule, error) {
	var w funcWhere
	if err := decodeWhereSelectors(where, modifierInjectHooks, &w); err != nil {
		return nil, err
	}
	r := InstFuncRule{
		InstBaseRule:         base,
		Func:                 w.Func,
		Recv:                 w.Recv,
		Before:               action.Before,
		After:                action.After,
		Path:                 action.Path,
		Signature:            w.Signature,
		SignatureContains:    w.SignatureContains,
		Result:               w.Result,
		LastResult:           w.LastResult,
		Param:                w.Param,
		ParamImplements:      w.ParamImplements,
		ResultImplements:     w.ResultImplements,
		LastResultImplements: w.LastResultImplements,
	}
	if err := r.validate(); err != nil {
		return nil, ex.Wrapf(err, "invalid func rule %q", base.Name)
	}
	return &r, nil
}

func (r *InstFuncRule) validate() error {
	if strings.TrimSpace(r.Func) == "" {
		return ex.Newf("func cannot be empty")
	}
	if err := validateFuncName(r.Func, r.Recv); err != nil {
		return err
	}
	if strings.TrimSpace(r.Before) == "" && strings.TrimSpace(r.After) == "" {
		return ex.Newf("before or after must be set")
	}
	if strings.TrimSpace(r.Path) == "" {
		return ex.Newf("path cannot be empty")
	}
	for _, f := range [...]struct{ key, name string }{
		{"param_implements", r.ParamImplements},
		{"result_implements", r.ResultImplements},
		{"last_result_implements", r.LastResultImplements},
	} {
		if strings.HasPrefix(strings.TrimSpace(f.name), "*") {
			return ex.Newf("%s must name an interface type, got %q", f.key, f.name)
		}
	}
	return nil
}

// validateFuncName rejects a func or recv that no declaration can have. A
// declaration matches only when its name equals funcName and its receiver
// type, without type parameters, equals recv, so any other spelling would
// load and then match nothing.
func validateFuncName(funcName, recv string) error {
	if !token.IsIdentifier(funcName) {
		return ex.Newf("func %q is not a valid Go identifier", funcName)
	}
	if recv != "" && !token.IsIdentifier(strings.TrimPrefix(recv, "*")) {
		return ex.Newf("recv %q must be a type name with an optional leading *, "+
			"without package or type parameters, such as *DB", recv)
	}
	return nil
}

// HasImplementsFilters reports whether r sets any of the *_implements
// sub-filters.
func (r *InstFuncRule) HasImplementsFilters() bool {
	return r.ParamImplements != "" || r.ResultImplements != "" || r.LastResultImplements != ""
}

// Identity returns a content-derived key used to generate trampoline and
// HookContext names. It is a function purely of what the rule does — its
// target, function/receiver, before/after hooks, hook path, and signature
// filters — never of the rule's name or its position in a do sequence.
//
// De-duplication: two rules that do the same thing share an identity, so they
// collapse to a single generated artifact instead of redeclaring it. The only
// remaining collision is between byte-identical rules, which are effectively the
// same rule. A rule's position in a do sequence is intentionally excluded — it
// does not change what a rule does; do-sequence order is preserved by the order
// in which the expanded rules are applied, not by the generated name.
//
// Deriving the identity from content (rather than a "name#index" string) closes
// the collision in issue #560, where a rule literally named "name#index" at
// application index 0 rendered the same string as "name" at index N.
//
// When adding a field to InstFuncRule that changes the generated instrumentation,
// include it here so the identity stays faithful to what the rule does.
//
// The key is built with explicit length prefixes ("len:value") instead of a
// delimiter, so it is injective for arbitrary field content. Type-name strings
// may legitimately contain any character — commas in function types, "|" in
// type constraints — so no printable separator is truly reserved; the length
// prefix marks where each value ends without relying on its content.
func (r *InstFuncRule) Identity() string {
	enc := func(s string) string { return strconv.Itoa(len(s)) + ":" + s }
	encList := func(xs []string) string {
		encs := make([]string, len(xs))
		for i, x := range xs {
			encs[i] = enc(x)
		}
		return strconv.Itoa(len(xs)) + ";" + strings.Join(encs, "")
	}
	encSig := func(s *FuncSignature) string {
		if s == nil {
			return "-" // absent: distinct from a present-but-empty signature
		}
		return "+" + encList(s.Args) + encList(s.Returns)
	}
	parts := []string{
		enc(r.Target.String()), enc(r.Version), enc(r.Func), enc(r.Recv),
		enc(r.Before), enc(r.After), enc(r.Path),
		enc(r.Result), enc(r.LastResult), enc(r.Param),
		encSig(r.Signature), encSig(r.SignatureContains),
	}
	// Appended only when set, so the identity of a rule without them stays
	// the same.
	if r.HasImplementsFilters() {
		parts = append(parts, enc(r.ParamImplements), enc(r.ResultImplements), enc(r.LastResultImplements))
	}
	if r.Instance > 0 {
		parts = append(parts, enc(strconv.Itoa(r.Instance)))
	}
	return util.CRC32(strings.Join(parts, ""))
}
