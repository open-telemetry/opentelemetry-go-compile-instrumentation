// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package matcher

import (
	"encoding/json"
	"fmt"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/internal/rule"
)

// CanonicalRuleJSON returns a deterministic digest key for r with any
// ResolvedPath cleared and optional path normalization applied.
func CanonicalRuleJSON(r rule.InstRule, normalize func([]byte) []byte) (string, error) {
	val := any(r)
	switch rt := r.(type) {
	case *rule.InstFuncRule:
		cp := *rt
		cp.ResolvedPath = ""
		val = &cp
	case *rule.InstFileRule:
		cp := *rt
		cp.ResolvedPath = ""
		val = &cp
	}
	raw, err := json.Marshal(val)
	if err != nil {
		return "", ex.Wrapf(err, "marshaling rule %q for digest", r.GetName())
	}
	if normalize != nil {
		raw = normalize(raw)
	}
	return fmt.Sprintf("%T:%s", r, raw), nil
}
