// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package rule

import (
	"slices"
	"strings"
)

// selector is a where-clause key recognized by the structured rule schema
// (ADR-0003). Point selectors are hoisted to flat fields by Normalize; file
// and combinator keys stay nested under where.
type selector string

// modifier is a do-clause key that names the instrumentation action and,
// per docs/rules.md, declares the rule type.
type modifier string

// selector keys in the structured rule schema (where selectors, file/combinator keys, plus top-level target/version).
const (
	selectorTarget            selector = "target"
	selectorVersion           selector = "version"
	selectorFunc              selector = "func"
	selectorRecv              selector = "recv"
	selectorStruct            selector = "struct"
	selectorStructLiteral     selector = "struct_literal"
	selectorFunctionCall      selector = "function_call"
	selectorMethodCall        selector = "method_call"
	selectorDirective         selector = "directive"
	selectorKind              selector = "kind"
	selectorIdentifier        selector = "identifier"
	selectorSignature         selector = "signature"
	selectorSignatureContains selector = "signature_contains"
	selectorResult            selector = "result"
	selectorLastResult        selector = "last_result"
	selectorParam             selector = "param"
	selectorPattern           selector = "pattern"
	selectorPlacement         selector = "placement"
	selectorFile              selector = "file"
	selectorAllOf             selector = "all-of"
	selectorOneOf             selector = "one-of"
	selectorNot               selector = "not"

	// Signature selectors that check types with go/types.
	selectorParamImplements      selector = "param_implements"
	selectorResultImplements     selector = "result_implements"
	selectorLastResultImplements selector = "last_result_implements"
)

// do modifiers (docs/rules.md § modifier names → rule types).
const (
	modifierInjectHooks     modifier = "inject_hooks"
	modifierInjectCode      modifier = "inject_code"
	modifierAddStructFields modifier = "add_struct_fields"
	modifierAddFile         modifier = "add_file"
	modifierWrapCall        modifier = "wrap_call"
	modifierExpandDirective modifier = "expand_directive"
	modifierAssignValue     modifier = "assign_value"
	modifierSetFields       modifier = "set_fields"
	modifierWrapLiteral     modifier = "wrap_literal"
	modifierExposeVars      modifier = "expose_vars"
)

// String forms used as YAML / map keys. Existing call sites (normalize,
// match) keep using these aliases so the registry is a single source of truth
// without forcing every consumer onto the typed selector/modifier APIs.
const (
	selTarget            = string(selectorTarget)
	selVersion           = string(selectorVersion)
	selFunc              = string(selectorFunc)
	selRecv              = string(selectorRecv)
	selStruct            = string(selectorStruct)
	selStructLiteral     = string(selectorStructLiteral)
	selFunctionCall      = string(selectorFunctionCall)
	selMethodCall        = string(selectorMethodCall)
	selDirective         = string(selectorDirective)
	selKind              = string(selectorKind)
	selIdentifier        = string(selectorIdentifier)
	selSignature         = string(selectorSignature)
	selSignatureContains = string(selectorSignatureContains)
	selResult            = string(selectorResult)
	selLastResult        = string(selectorLastResult)
	selParam             = string(selectorParam)
	selPattern           = string(selectorPattern)
	selPlacement         = string(selectorPlacement)

	selParamImplements      = string(selectorParamImplements)
	selResultImplements     = string(selectorResultImplements)
	selLastResultImplements = string(selectorLastResultImplements)

	whereFile = string(selectorFile)
	combAllOf = string(selectorAllOf)
	combOneOf = string(selectorOneOf)
	combNot   = string(selectorNot)

	// rawField is the modifier-output key produced by normalize for raw rules.
	rawField = "raw"

	// orderField is the modifier key that sets the order in which a rule is
	// applied to a file.
	orderField = "order"
)

// acceptsOrder reports whether the modifier m accepts an order.
func acceptsOrder(m string) bool {
	return m == string(modifierInjectCode) || m == string(modifierExpandDirective)
}

// requiredModifiers lists, in a stable order, the modifiers whose rule type
// (func, raw, struct and decl rules) accepts the top-level required key.
func requiredModifiers() []modifier {
	return []modifier{modifierInjectHooks, modifierInjectCode, modifierAddStructFields, modifierAssignValue}
}

// acceptsRequired reports whether the modifier m accepts the top-level required key.
func acceptsRequired(m string) bool {
	return slices.Contains(requiredModifiers(), modifier(m))
}

// Structured top-level keys and modifier payload keys.
const (
	keyTarget   = selTarget
	keyVersion  = selVersion
	keyWhere    = "where"
	keyDo       = "do"
	keyImports  = "imports"
	keyName     = "name"
	keyRequired = "required"

	fieldBefore       = "before"
	fieldAfter        = "after"
	fieldPath         = "path"
	fieldLinks        = "links"
	fieldLang         = "lang"
	fieldNewField     = "new_field"
	fieldField        = "field"
	fieldReplace      = "replace"
	fieldWrap         = "wrap"
	fieldTemplate     = "template"
	fieldPointer      = "pointer"
	fieldValue        = "value"
	fieldType         = "type"
	fieldAccessors    = "accessors"
	fieldVariadicType = "variadic_type"
	fieldAppendArgs   = "append_args"
	fieldNames        = "names"
)

const (
	shortKeyMaxLen  = 4
	mediumKeyMaxLen = 8
	smallEditLimit  = 1
	mediumEditLimit = 2
	largeEditLimit  = 3
)

// File predicate keys nested under where.file (matching FilterDef).
const (
	fileHasFunc      = "has_func"
	fileHasRecv      = "has_recv"
	fileHasDirective = "has_directive"
	fileHasStruct    = "has_struct"
	fileHasPackage   = "has_package"
	fileIsTest       = "is_test"

	structKeyExported   = "exported"
	structKeyImplements = "implements"
)

// selectors lists every key that may appear inside where (point selectors,
// file group, and combinators). target/version are intentionally included so
// isValidSelector can distinguish "known but misplaced" from "unknown";
// normalizeWhere still rejects them inside where.

//nolint:gochecknoglobals // lookup set derived from allSelectors(); intentionally package-level so isValidSelector can query it without reconstruction
var selectors = toSet(allSelectors())

// toSet builds a lookup set from an ordered slice, so the set can never
// drift from the slice it is derived from.
func toSet[T comparable](items []T) map[T]struct{} {
	set := make(map[T]struct{}, len(items))
	for _, item := range items {
		set[item] = struct{}{}
	}
	return set
}

//nolint:gochecknoglobals // lookup set derived from allModifiers(); intentionally package-level so isValidModifier can query it without reconstruction
var modifiers = toSet(allModifiers())

// isValidSelector reports whether s is part of the rule schema's selector
// vocabulary. This includes target/version, which are valid selectors but
// are rejected specifically when used inside a where block — see
// normalizeWhere.
func isValidSelector(s string) bool {
	_, ok := selectors[selector(s)]
	return ok
}

// isValidModifier reports whether s is a known do-clause modifier name.
func isValidModifier(s string) bool {
	_, ok := modifiers[modifier(s)]
	return ok
}

// allSelectors returns every registered where selector in a stable order.
func allSelectors() []selector {
	return []selector{
		selectorTarget,
		selectorVersion,
		selectorFunc,
		selectorRecv,
		selectorStruct,
		selectorStructLiteral,
		selectorFunctionCall,
		selectorMethodCall,
		selectorDirective,
		selectorKind,
		selectorIdentifier,
		selectorSignature,
		selectorSignatureContains,
		selectorResult,
		selectorLastResult,
		selectorParam,
		selectorParamImplements,
		selectorResultImplements,
		selectorLastResultImplements,
		selectorPattern,
		selectorPlacement,
		selectorFile,
		selectorAllOf,
		selectorOneOf,
		selectorNot,
	}
}

// allModifiers returns every registered do modifier in a stable order.
func allModifiers() []modifier {
	return []modifier{
		modifierInjectHooks,
		modifierInjectCode,
		modifierAddStructFields,
		modifierAddFile,
		modifierWrapCall,
		modifierExpandDirective,
		modifierAssignValue,
		modifierSetFields,
		modifierWrapLiteral,
		modifierExposeVars,
	}
}

// allTopLevelKeys returns every valid top-level key of a structured rule.
func allTopLevelKeys() []string {
	return []string{keyTarget, keyVersion, keyWhere, keyDo, keyImports, keyName, keyRequired}
}

// allWhereFileKeys returns every valid key inside a where.file predicate node.
func allWhereFileKeys() []string {
	return []string{
		combAllOf,
		combOneOf,
		combNot,
		fileHasFunc,
		fileHasRecv,
		fileHasDirective,
		fileHasStruct,
		fileHasPackage,
		fileIsTest,
	}
}

// validWhereSelectorStrings returns every selector string accepted inside a
// where clause (excluding top-level-only target/version).
func validWhereSelectorStrings() []string {
	all := allSelectors()
	out := make([]string, 0, len(all))
	for _, s := range all {
		if s == selectorTarget || s == selectorVersion {
			continue
		}
		out = append(out, string(s))
	}
	return out
}

// validModifierStrings returns every registered modifier name as a string slice.
func validModifierStrings() []string {
	all := allModifiers()
	out := make([]string, 0, len(all))
	for _, m := range all {
		out = append(out, string(m))
	}
	return out
}

// modifierSchema describes the allowed payload keys and compatible where
// selectors for a single do modifier.
type modifierSchema struct {
	payloadKeys   []string
	requiredWhere []string // at least one of these selectors must be set when non-empty
	allowedWhere  []string
}

func lookupModifierSchema(m modifier) (modifierSchema, bool) {
	switch m {
	case modifierInjectHooks:
		return modifierSchema{
			payloadKeys:   []string{fieldBefore, fieldAfter, fieldPath},
			requiredWhere: []string{selFunc},
			allowedWhere: []string{
				selFunc, selRecv, selSignature, selSignatureContains,
				selResult, selLastResult, selParam,
				selParamImplements, selResultImplements, selLastResultImplements,
			},
		}, true
	case modifierInjectCode:
		return modifierSchema{
			payloadKeys: []string{rawField, fieldLang, orderField},
			// Without func, a signature filter selects the functions.
			requiredWhere: []string{
				selFunc, selSignature, selSignatureContains, selResult, selLastResult, selParam,
			},
			allowedWhere: []string{
				selFunc, selRecv, selKind, selSignature, selSignatureContains,
				selResult, selLastResult, selParam, selPattern, selPlacement,
			},
		}, true
	case modifierAddStructFields:
		return modifierSchema{
			payloadKeys:   []string{fieldNewField},
			requiredWhere: []string{selStruct},
			allowedWhere:  []string{selStruct},
		}, true
	case modifierAddFile:
		return modifierSchema{
			payloadKeys: []string{whereFile, fieldPath, fieldLinks},
		}, true
	case modifierWrapCall:
		return modifierSchema{
			payloadKeys:   []string{fieldReplace, fieldAppendArgs, fieldVariadicType},
			requiredWhere: []string{selFunctionCall, selMethodCall},
			allowedWhere:  []string{selFunctionCall, selMethodCall},
		}, true
	case modifierExpandDirective:
		return modifierSchema{
			payloadKeys:   []string{fieldTemplate, orderField},
			requiredWhere: []string{selDirective},
			allowedWhere:  []string{selDirective},
		}, true
	case modifierAssignValue:
		return modifierSchema{
			payloadKeys:   []string{fieldReplace, fieldWrap},
			requiredWhere: []string{selIdentifier},
			allowedWhere:  []string{selIdentifier, selKind},
		}, true
	case modifierSetFields:
		return modifierSchema{
			payloadKeys:   []string{fieldField},
			requiredWhere: []string{selStructLiteral},
			allowedWhere:  []string{selStructLiteral},
		}, true
	case modifierWrapLiteral:
		return modifierSchema{
			payloadKeys:   []string{fieldPointer, fieldValue},
			requiredWhere: []string{selStructLiteral},
			allowedWhere:  []string{selStructLiteral},
		}, true
	case modifierExposeVars:
		return modifierSchema{
			payloadKeys: []string{fieldNames},
		}, true
	default:
		return modifierSchema{}, false
	}
}

func signatureKeys() []string {
	return []string{"args", "returns"}
}

func structSelectorKeys() []string {
	return []string{structKeyExported, structKeyImplements}
}

func structFieldKeys() []string {
	return []string{keyName, fieldType, fieldAccessors}
}

func litFieldKeys() []string {
	return []string{keyName, fieldValue, fieldWrap}
}

func isValidTopLevelKey(k string) bool {
	return slices.Contains(allTopLevelKeys(), k)
}

func isValidWhereFileKey(k string) bool {
	return slices.Contains(allWhereFileKeys(), k)
}

func isModifierPayloadKey(k string) bool {
	for _, m := range allModifiers() {
		spec, ok := lookupModifierSchema(m)
		if ok && slices.Contains(spec.payloadKeys, k) {
			return true
		}
	}
	return false
}

// suggestName returns the closest candidate to input if within a tight edit
// distance threshold, or "" when no close match exists.
func suggestName(input string, candidates []string) string {
	if input == "" || len(candidates) == 0 {
		return ""
	}
	normInput := stripSeparators(input)
	for _, c := range candidates {
		if c != input && stripSeparators(c) == normInput {
			return c
		}
	}

	lowerInput := strings.ToLower(input)
	best := ""
	bestDist := -1
	for _, c := range candidates {
		if c == input {
			continue
		}
		lowerCand := strings.ToLower(c)
		dist := levenshtein(lowerInput, lowerCand)
		maxLen := max(len(lowerInput), len(lowerCand))
		limit := editDistanceLimit(maxLen)
		if dist > limit || dist*2 > maxLen {
			continue
		}
		if best == "" || dist < bestDist || (dist == bestDist && len(c) < len(best)) {
			best = c
			bestDist = dist
		}
	}
	return best
}

func editDistanceLimit(maxLen int) int {
	switch {
	case maxLen <= shortKeyMaxLen:
		return smallEditLimit
	case maxLen <= mediumKeyMaxLen:
		return mediumEditLimit
	default:
		return largeEditLimit
	}
}

func stripSeparators(s string) string {
	s = strings.ToLower(s)
	s = strings.ReplaceAll(s, "_", "")
	s = strings.ReplaceAll(s, "-", "")
	return s
}

func levenshtein(a, b string) int {
	ra := []rune(a)
	rb := []rune(b)
	if len(ra) == 0 {
		return len(rb)
	}
	if len(rb) == 0 {
		return len(ra)
	}
	prev := make([]int, len(rb)+1)
	curr := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		curr[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			curr[j] = min(prev[j]+1, curr[j-1]+1, prev[j-1]+cost)
		}
		prev, curr = curr, prev
	}
	return prev[len(rb)]
}
