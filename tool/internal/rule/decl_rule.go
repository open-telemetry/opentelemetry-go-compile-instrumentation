// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package rule

import (
	"go/parser"
	"strings"

	"github.com/valyala/fasttemplate"
	"go.yaml.in/yaml/v3"

	"go.opentelemetry.io/otelc/tool/ex"
)

// InstDeclRule represents a rule that matches a named top-level declaration
// (function, type, variable, or constant) and applies an action to it.
//
// Exactly one of replace or wrap must be set.
//
// Example YAML (replace):
//
//	assign_default_transport:
//	  target: net/http
//	  kind: var
//	  identifier: DefaultTransport
//	  replace: |
//	    &http.Transport{MaxIdleConns: 100}
//
// Example YAML (wrap):
//
//	wrap_default_transport:
//	  target: net/http
//	  kind: var
//	  identifier: DefaultTransport
//	  wrap: "otelhttp.NewTransport({{ . }})"
//	  imports:
//	    otelhttp: "go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
type InstDeclRule struct {
	InstBaseRule `yaml:",inline"`

	Kind       string `json:"kind"           yaml:"kind"`
	Identifier string `json:"identifier"     yaml:"identifier"`
	Replace    string `json:"replace"        yaml:"replace"`
	Wrap       string `json:"wrap,omitempty" yaml:"wrap,omitempty"`
}

type declWhere struct {
	Kind       string `yaml:"kind"`
	Identifier string `yaml:"identifier"`
}

// NewInstDeclRule constructs and validates an InstDeclRule from the shared
// base metadata, the rule's where selectors, and the assign_value payload.
func NewInstDeclRule(base InstBaseRule, where *yaml.Node, action *DeclAction) (*InstDeclRule, error) {
	var w declWhere
	if err := decodeWhereSelectors(where, modifierAssignValue, &w); err != nil {
		return nil, err
	}
	r := InstDeclRule{
		InstBaseRule: base,
		Kind:         w.Kind,
		Identifier:   w.Identifier,
		Replace:      action.Replace,
		Wrap:         action.Wrap,
	}
	if err := r.validate(); err != nil {
		return nil, ex.Wrapf(err, "invalid decl rule %q", base.Name)
	}
	return &r, nil
}

// validDeclKinds lists accepted values for the kind field.
// An empty string ("") means match any kind.
var validDeclKinds = map[string]bool{ //nolint:gochecknoglobals // private lookup table
	"":      true, // match any
	"func":  true,
	"var":   true,
	"const": true,
	"type":  true,
}

func (r *InstDeclRule) validate() error {
	if strings.TrimSpace(r.Identifier) == "" {
		return ex.Newf("identifier cannot be empty")
	}
	if !validDeclKinds[r.Kind] {
		return ex.Newf("kind %q is invalid; must be one of: func, var, const, type, or empty", r.Kind)
	}
	hasReplace := strings.TrimSpace(r.Replace) != ""
	hasWrap := strings.TrimSpace(r.Wrap) != ""

	if r.Kind == "func" || r.Kind == "type" {
		if hasReplace {
			return ex.Newf("replace is not valid when kind is %q", r.Kind)
		}
		if hasWrap {
			return ex.Newf("wrap is not valid when kind is %q", r.Kind)
		}
		return ex.Newf("kind %q has no supported advice; use var or const to replace or wrap a value", r.Kind)
	}

	if !hasReplace && !hasWrap {
		return ex.Newf("one of replace or wrap must be set")
	}
	if hasReplace && hasWrap {
		return ex.Newf("replace and wrap are mutually exclusive")
	}

	if hasReplace {
		if _, err := parser.ParseExpr(r.Replace); err != nil {
			return ex.Wrapf(err, "invalid replace expression syntax: %q", r.Replace)
		}
	}

	if hasWrap {
		if !replacePlaceholderPattern.MatchString(r.Wrap) {
			return ex.Newf(
				"wrap template must contain {{ . }} placeholder (also accepts {{.}}, {{- . -}}, etc.)",
			)
		}
		if _, err := fasttemplate.NewTemplate(r.Wrap, "{{", "}}"); err != nil {
			return ex.Wrapf(err, "invalid wrap template syntax: %q", r.Wrap)
		}
		dummyExpr := replacePlaceholderPattern.ReplaceAllString(r.Wrap, "__otelc_orig__")
		if _, err := parser.ParseExpr(dummyExpr); err != nil {
			return ex.Wrapf(err, "invalid wrap expression syntax: %q", r.Wrap)
		}
	}

	return nil
}
