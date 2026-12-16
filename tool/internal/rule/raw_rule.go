// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package rule

import (
	"go/version"
	"regexp"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/util"
)

// InstRawRule represents a rule that allows raw Go source code injection into
// appropriate target function locations. For example, if we want to inject
// raw code at the entry of target function Bar, we can define a rule:
//
//	rule:
//		name: "newrule"
//		target: "main"
//		func: "Bar"
//		recv: "*Recv"
//		raw: "println(\"Hello, World!\")"
//		pattern: "^name := getName\\(\\)$"
//		placement: before|after
//
// Optional signature sub-filters narrow matching beyond name and receiver,
// using the same fields and semantics as InstFuncRule:
//
//	signature:
//	  args: [context.Context, string]
//	  returns: [error]
//	signature_contains:
//	  args: [context.Context]
//	result: error
//	last_result: error
//	param: context.Context
type InstRawRule struct {
	InstBaseRule `yaml:",inline"`

	Func              string         `json:"func"                         yaml:"func"`
	Recv              string         `json:"recv"                         yaml:"recv"`
	Raw               string         `json:"raw"                          yaml:"raw"`
	Pattern           string         `json:"pattern,omitempty"            yaml:"pattern,omitempty"`
	Placement         string         `json:"placement,omitempty"          yaml:"placement,omitempty"`
	Signature         *FuncSignature `json:"signature,omitempty"          yaml:"signature"`
	SignatureContains *FuncSignature `json:"signature_contains,omitempty" yaml:"signature_contains"`
	Result            string         `json:"result,omitempty"             yaml:"result"`
	LastResult        string         `json:"last_result,omitempty"        yaml:"last_result"`
	Param             string         `json:"param,omitempty"              yaml:"param"`
	Lang              string         `json:"lang,omitempty"               yaml:"lang,omitempty"`
}

type rawWhere struct {
	Func              string         `yaml:"func"`
	Recv              string         `yaml:"recv"`
	Pattern           string         `yaml:"pattern"`
	Placement         string         `yaml:"placement"`
	Signature         *FuncSignature `yaml:"signature"`
	SignatureContains *FuncSignature `yaml:"signature_contains"`
	Result            string         `yaml:"result"`
	LastResult        string         `yaml:"last_result"`
	Param             string         `yaml:"param"`
}

// NewInstRawRule constructs and validates an InstRawRule from the shared
// base metadata, the rule's where selectors, and the inject_code payload.
func NewInstRawRule(base InstBaseRule, where *yaml.Node, action *CodeAction) (*InstRawRule, error) {
	var w rawWhere
	if err := decodeWhereSelectors(where, modifierInjectCode, &w); err != nil {
		return nil, err
	}
	base.Order = action.Order
	r := InstRawRule{
		InstBaseRule:      base,
		Func:              w.Func,
		Recv:              w.Recv,
		Raw:               action.Raw,
		Pattern:           w.Pattern,
		Placement:         w.Placement,
		Signature:         w.Signature,
		SignatureContains: w.SignatureContains,
		Result:            w.Result,
		LastResult:        w.LastResult,
		Param:             w.Param,
		Lang:              action.Lang,
	}
	if err := r.validate(); err != nil {
		return nil, ex.Wrapf(err, "invalid raw rule %q", base.Name)
	}
	return &r, nil
}

func (r *InstRawRule) validate() error {
	if strings.TrimSpace(r.Func) == "" {
		return ex.Newf("func cannot be empty")
	}
	if err := validateFuncName(r.Func, r.Recv); err != nil {
		return err
	}
	if strings.TrimSpace(r.Raw) == "" {
		return ex.Newf("raw cannot be empty")
	}
	// raw is only treated as a template when it contains "{{"
	if strings.Contains(r.Raw, "{{") {
		if _, err := ParseFuncTemplate(r.Raw); err != nil {
			return ex.Wrapf(err, "invalid template syntax in raw")
		}
	}
	if _, err := regexp.Compile(r.Pattern); err != nil {
		return ex.Wrapf(err, "invalid regex pattern for raw rule: %q", r.Pattern)
	}
	if r.Placement != "" && r.Placement != "before" && r.Placement != "after" {
		return ex.Newf("invalid placement value: %q, must be 'before' or 'after'", r.Placement)
	}
	if r.Lang != "" {
		norm, err := normalizeLang(r.Lang)
		if err != nil {
			return err
		}
		r.Lang = norm
	}
	return nil
}

// normalizeLang normalizes a Go language version string (such as "go1.18" or "1.18")
// to canonical "go1.X" form.
func normalizeLang(v string) (string, error) {
	candidate := strings.TrimSpace(v)
	if !strings.HasPrefix(candidate, "go") {
		candidate = "go" + candidate
	}
	lang := version.Lang(candidate)
	if lang == "" {
		return "", ex.Newf("invalid lang %q for raw rule", v)
	}
	return lang, nil
}

// Identity returns a content-derived key used to salt the synthetic argument
// and return-value names FuncArgument/FuncReturn assign (see
// collectArguments/collectReturnValues), the same way
// InstDirectiveRule.Identity salts directive-rule template names (issue
// #560, PR #1035). It is a function purely of what the rule does — its
// target, version, func, and raw code — never of the rule's name.
func (r *InstRawRule) Identity() string {
	enc := func(s string) string { return strconv.Itoa(len(s)) + ":" + s }
	parts := []string{enc(r.Target.String()), enc(r.Version), enc(r.Func), enc(r.Recv), enc(r.Raw)}
	if r.Lang != "" {
		parts = append(parts, enc(r.Lang))
	}
	return util.CRC32(strings.Join(parts, ""))
}
