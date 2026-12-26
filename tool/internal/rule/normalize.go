// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package rule

import (
	"fmt"
	"maps"
	"strconv"
	"strings"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/util"
)

// Normalize detects the structured target/version + where + do format defined
// in ADR-0003 and expands it into one or more flat rule maps expected by the
// existing rule constructors. If the fields map contains neither "where" nor
// "do", it is returned unchanged as a single-element slice (legacy passthrough
// for inline test strings). Each where.one-of alternative expands into its own
// flat rule(s), one per do modifier.
//
// Canonical structured form:
//
//	rule_name:
//	  target: database/sql
//	  version: "v1.0.0,v2.0.0"
//	  where:
//	    func: Open
//	    file:
//	      has_func: init
//	  do:
//	    - inject_hooks:
//	        before: BeforeOpen
//	        path: "github.com/example/sql"
//	  imports:
//	    fmt: fmt
//
// `do` accepts two YAML shapes; both normalize to the same ordered list:
//
//   - sequence: `do: - inject_hooks: ...` (canonical, supports N modifiers)
//   - map:      `do: inject_hooks: ...`   (sugar for a single-modifier rule)
//
// Flat (internal) form that rule constructors consume:
//
//	target: database/sql
//	version: "v1.0.0,v2.0.0"
//	func: Open
//	before: BeforeOpen
//	path: "github.com/example/sql"
//	where:
//	  file:
//	    has_func: init
//	imports:
//	  fmt: fmt
func Normalize(fields map[string]any) ([]map[string]any, error) {
	// Every key of a flat rule is at the top level, so a flat rule cannot set
	// order either.
	if _, hasOrder := fields[orderField]; hasOrder {
		return nil, ex.Newf("order must be set on a do modifier, not at the top level of the rule")
	}
	_, hasWhere := fields[keyWhere]
	_, hasDo := fields[keyDo]
	_, hasRequired := fields[keyRequired]
	if !hasWhere && !hasDo {
		// Only some modifiers accept required, and a flat rule names none.
		if hasRequired {
			return nil, ex.Newf("required can only be set on a structured rule with where and do")
		}
		return []map[string]any{fields}, nil
	}
	if !hasDo {
		return nil, ex.Newf("structured rule is missing do")
	}

	common := make(map[string]any)

	// Copy top-level fields (e.g. imports, name) that sit outside where/do.
	for k, v := range fields {
		if k != keyWhere && k != keyDo {
			common[k] = v
		}
	}

	// Each where.one-of alternative yields its own set of flat selectors (a
	// base); without one-of there is exactly one base.
	bases := []map[string]any{common}
	if whereRaw, ok := fields[keyWhere]; ok {
		var err error
		if bases, err = expandWhereBases(common, whereRaw); err != nil {
			return nil, err
		}
	}

	doItems, err := normalizeDo(fields[keyDo], hasRequired)
	if err != nil {
		return nil, err
	}

	// Expand each do modifier into its own flat rule, preserving do-sequence
	// order. The instrument phase keeps this order between rules of the same
	// kind unless a modifier sets order.
	normalized := make([]map[string]any, 0, len(bases)*len(doItems))
	for _, base := range bases {
		for _, item := range doItems {
			flat := maps.Clone(base)
			maps.Copy(flat, item)
			normalized = append(normalized, flat)
		}
	}

	return normalized, nil
}

// expandWhereBases turns the raw where value into one base rule per where
// alternative: a single base without one-of, one per alternative with it. Each
// base starts from a clone of common and receives the flat selectors of its
// where.
func expandWhereBases(common map[string]any, whereRaw any) ([]map[string]any, error) {
	whereMap, isMap := whereRaw.(map[string]any)
	if !isMap {
		return nil, ex.Newf("where must be a map")
	}

	whereMaps := []map[string]any{whereMap}
	if oneOfRaw, hasOneOf := whereMap[combOneOf]; hasOneOf {
		var err error
		if whereMaps, err = expandWhereOneOf(oneOfRaw, whereMap); err != nil {
			return nil, err
		}
	}

	bases := make([]map[string]any, 0, len(whereMaps))
	for _, where := range whereMaps {
		base := maps.Clone(common)
		normalizedWhere, err := normalizeWhere(base, where)
		if err != nil {
			return nil, err
		}
		if len(normalizedWhere) > 0 {
			base[keyWhere] = normalizedWhere
		}
		bases = append(bases, base)
	}
	return bases, nil
}

// expandWhereOneOf returns one where map per where.one-of alternative. Each
// map holds the selectors written next to one-of (for example recv or file)
// plus the single selector of that alternative. Only func, function_call,
// method_call, and struct_literal may be used as alternatives.
func expandWhereOneOf(oneOfRaw any, where map[string]any) ([]map[string]any, error) {
	oneOfSlice, isSlice := oneOfRaw.([]any)
	if !isSlice {
		return nil, ex.Newf("where.one-of must be a list")
	}

	if len(oneOfSlice) == 0 {
		return nil, ex.Newf("where.one-of must not be empty")
	}

	normWhere := maps.Clone(where)
	delete(normWhere, combOneOf)

	// The alternatives provide the primary selector, so one set next to one-of
	// would be silently replaced or combined with them.
	for _, key := range []string{selFunc, selFunctionCall, selMethodCall, selStructLiteral} {
		if _, exists := normWhere[key]; exists {
			return nil, ex.Newf(
				"where.%s cannot be used together with where.one-of; add it as a one-of alternative", key)
		}
	}

	var whereMaps []map[string]any
	for i, itemRaw := range oneOfSlice {
		itemMap, isMap := itemRaw.(map[string]any)
		if !isMap {
			return nil, ex.Newf("where.one-of[%d] must be a map", i)
		}

		if len(itemMap) != 1 {
			return nil, ex.Newf("where.one-of[%d] must set exactly one selector", i)
		}

		whereClone := maps.Clone(normWhere)
		for key, value := range itemMap {
			switch key {
			case selFunc, selFunctionCall, selMethodCall, selStructLiteral:
				whereClone[key] = value
			default:
				return nil, ex.Newf(
					"where.one-of[%d]: selector %q is not supported; use %q, %q, %q, or %q",
					i, key, selFunc, selFunctionCall, selMethodCall, selStructLiteral)
			}
		}

		whereMaps = append(whereMaps, whereClone)
	}
	return whereMaps, nil
}

// normalizeWhere splits the where map into selectors that get hoisted to the
// flat common fields (rule-level point selectors) and selectors that stay
// nested under where (file predicates, qualifier composition).
//
// target/version are explicitly rejected here because they belong to the
// top-level package selector slot per ADR-0003.
func normalizeWhere(common, where map[string]any) (map[string]any, error) {
	if _, exists := where[selTarget]; exists {
		return nil, ex.Newf("target must be top-level, not inside where")
	}
	if _, exists := where[selVersion]; exists {
		return nil, ex.Newf("version must be top-level, not inside where")
	}

	normalized := make(map[string]any)
	for key, value := range where {
		if !isValidSelector(key) {
			if suggestion := suggestName(key, validWhereSelectorStrings()); suggestion != "" {
				return nil, ex.Newf("unsupported where key %q (did you mean %q?)", key, suggestion)
			}
			return nil, ex.Newf("unsupported where key %q", key)
		}
		switch key {
		case selFunc, selRecv, selStruct, selStructLiteral, selFunctionCall, selMethodCall, selDirective,
			selKind, selIdentifier, selSignature, selSignatureContains, selResult, selLastResult, selParam,
			selParamImplements, selResultImplements, selLastResultImplements, selPattern, selPlacement:
			common[key] = value
		case whereFile:
			if _, ok := value.(map[string]any); !ok {
				return nil, ex.Newf("where.file must be a map")
			}
			normalized[key] = value
		case combAllOf, combOneOf, combNot:
			normalized[key] = value
		default:
			// isValidSelector includes target/version, which are rejected above,
			// and any future registry entry must be handled explicitly here.
			return nil, ex.Newf("unsupported where key %q", key)
		}
	}

	return normalized, nil
}

// normalizeDo accepts the two YAML shapes for do:
//
//   - sequence of single-key modifier maps (canonical);
//   - single-key map (sugar for a one-element sequence).
//
// Both shapes produce the same internal representation: an ordered list of
// modifier-payload maps, one per modifier entry. required reports whether the
// rule sets the top-level required key, which every modifier must accept.
func normalizeDo(doRaw any, required bool) ([]map[string]any, error) {
	switch typed := doRaw.(type) {
	case []any:
		return normalizeDoSequence(typed, required)
	case map[string]any:
		return normalizeDoMap(typed, required)
	default:
		return nil, ex.Newf("do must be a single-key map or a non-empty list of single-key modifier objects")
	}
}

func normalizeDoSequence(items []any, required bool) ([]map[string]any, error) {
	if len(items) == 0 {
		return nil, ex.Newf("do must not be empty")
	}

	normalized := make([]map[string]any, 0, len(items))
	for idx, item := range items {
		modifierMap, isMap := item.(map[string]any)
		if !isMap {
			return nil, ex.Newf("do[%d] must be a single-key modifier object", idx)
		}
		if len(modifierMap) != 1 {
			return nil, ex.Newf("do[%d] must contain exactly one modifier key", idx)
		}
		for modifierName, modifierRaw := range modifierMap {
			if !isValidModifier(modifierName) {
				if suggestion := suggestName(modifierName, validModifierStrings()); suggestion != "" {
					return nil, ex.Newf(
						"do[%d]: unsupported modifier %q (did you mean %q?)",
						idx,
						modifierName,
						suggestion,
					)
				}
				return nil, ex.Newf("do[%d]: unsupported modifier %q", idx, modifierName)
			}
			modifierFields, hasModifierFields := modifierRaw.(map[string]any)
			if !hasModifierFields {
				return nil, ex.Newf("do[%d] modifier payload must be a map", idx)
			}
			if err := checkOrder(fmt.Sprintf("do[%d]: ", idx), modifierName, modifierFields); err != nil {
				return nil, err
			}
			if err := checkRequired(fmt.Sprintf("do[%d]: ", idx), modifierName, required); err != nil {
				return nil, err
			}
			normalized = append(normalized, maps.Clone(modifierFields))
		}
	}

	return normalized, nil
}

func normalizeDoMap(modifier map[string]any, required bool) ([]map[string]any, error) {
	if len(modifier) == 0 {
		return nil, ex.Newf("do must not be empty")
	}
	if len(modifier) != 1 {
		return nil, ex.Newf(
			"do must contain exactly one modifier key when written as a map; " +
				"use the sequence form for multiple modifiers",
		)
	}
	for modifierName, modifierRaw := range modifier {
		if !isValidModifier(modifierName) {
			if suggestion := suggestName(modifierName, validModifierStrings()); suggestion != "" {
				return nil, ex.Newf("unsupported modifier %q (did you mean %q?)", modifierName, suggestion)
			}
			return nil, ex.Newf("unsupported modifier %q", modifierName)
		}
		modifierFields, ok := modifierRaw.(map[string]any)
		if !ok {
			return nil, ex.Newf("do modifier payload must be a map")
		}
		if err := checkOrder("", modifierName, modifierFields); err != nil {
			return nil, err
		}
		if err := checkRequired("", modifierName, required); err != nil {
			return nil, err
		}
		return []map[string]any{maps.Clone(modifierFields)}, nil
	}
	// The len-1 map check above guarantees the loop body runs exactly once
	// and returns; reaching this point would mean the runtime broke the map
	// iteration contract.
	util.ShouldNotReachHere()
	return nil, nil
}

// checkOrder reports an error when the payload of the modifier named
// modifierName sets an order that the modifier does not accept, or that is
// not an integer. prefix starts the error message.
func checkOrder(prefix, modifierName string, payload map[string]any) error {
	value, ok := payload[orderField]
	if !ok {
		return nil
	}
	if !acceptsOrder(modifierName) {
		return ex.Newf("%smodifier %q does not accept order; only %q and %q accept it",
			prefix, modifierName, modifierInjectCode, modifierExpandDirective)
	}
	if _, isInt := value.(int); !isInt {
		return ex.Newf("%sorder must be an integer, got %v", prefix, value)
	}
	return nil
}

// checkRequired reports an error when the rule sets the top-level required key
// and the modifier named modifierName does not accept it. prefix starts the
// error message.
func checkRequired(prefix, modifierName string, required bool) error {
	if !required || acceptsRequired(modifierName) {
		return nil
	}
	accepted := make([]string, 0, len(requiredModifiers()))
	for _, m := range requiredModifiers() {
		accepted = append(accepted, strconv.Quote(string(m)))
	}
	return ex.Newf("%smodifier %q does not accept required; only %s accept it",
		prefix, modifierName, strings.Join(accepted, ", "))
}
