// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package rule

import (
	"go/version"
	"regexp"
	"strconv"
	"strings"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/util"
	"go.yaml.in/yaml/v3"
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
//
// Without func, the rule matches every function, method, and function literal
// whose signature satisfies the sub-filters, so at least one of them is
// required. kind narrows the match to declarations (FuncKindDecl) or to
// function literals (FuncKindLiteral):
//
//	rule:
//		target: "main"
//		kind: func_literal
//		last_result: error
//		raw: "println(\"Hello, World!\")"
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
	Kind              string         `json:"kind,omitempty"               yaml:"kind"`
	Lang              string         `json:"lang,omitempty"               yaml:"lang,omitempty"`
}

// Values of the kind selector of a function rule.
const (
	// FuncKindDecl selects function and method declarations.
	FuncKindDecl = "func"
	// FuncKindLiteral selects function literals.
	FuncKindLiteral = "func_literal"
)

// NewInstRawRule loads and validates an InstRawRule from YAML data.
func NewInstRawRule(data []byte, name string) (*InstRawRule, error) {
	var r InstRawRule
	if err := yaml.Unmarshal(data, &r); err != nil {
		return nil, ex.Wrap(err)
	}
	if r.Name == "" {
		r.Name = name
	}
	if err := r.validate(); err != nil {
		return nil, ex.Wrapf(err, "invalid raw rule %q", name)
	}
	return &r, nil
}

func (r *InstRawRule) validate() error {
	if err := r.validateSelectors(); err != nil {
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

// validateSelectors checks that func, recv, kind, and pattern select the
// functions in a way the rule can apply to.
func (r *InstRawRule) validateSelectors() error {
	switch r.Kind {
	case "", FuncKindDecl, FuncKindLiteral:
	default:
		return ex.Newf("invalid kind %q, must be %q or %q", r.Kind, FuncKindDecl, FuncKindLiteral)
	}
	if r.Func != "" {
		if strings.TrimSpace(r.Func) == "" {
			return ex.Newf("func cannot be empty")
		}
		if r.Kind == FuncKindLiteral {
			return ex.Newf("kind %q cannot be combined with func, because a function literal has no name",
				FuncKindLiteral)
		}
		return nil
	}
	if r.Recv != "" {
		return ex.Newf("recv cannot be set without func")
	}
	if !r.hasSignatureFilter() {
		return ex.Newf("func cannot be empty unless a signature filter " +
			"(signature, signature_contains, result, last_result, or param) is set")
	}
	if r.Pattern != "" {
		return ex.Newf("pattern cannot be set without func")
	}
	return nil
}

// hasSignatureFilter reports whether r sets any of the signature sub-filters.
func (r *InstRawRule) hasSignatureFilter() bool {
	return r.Signature != nil || r.SignatureContains != nil || r.Result != "" || r.LastResult != "" ||
		r.Param != ""
}

// MatchesDecls reports whether r can match a function or method declaration.
func (r *InstRawRule) MatchesDecls() bool {
	return r.Kind != FuncKindLiteral
}

// MatchesLiterals reports whether r can match a function literal. Only a rule
// without func can.
func (r *InstRawRule) MatchesLiterals() bool {
	return r.Func == "" && r.Kind != FuncKindDecl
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
	// Appended only when set, so the identity of a rule without it stays the
	// same.
	if r.Kind != "" {
		parts = append(parts, enc(r.Kind))
	}
	return util.CRC32(strings.Join(parts, ""))
}
