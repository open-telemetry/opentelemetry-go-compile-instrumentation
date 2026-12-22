// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package rule

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
	"golang.org/x/mod/module"
	"golang.org/x/mod/semver"
)

const (
	yamlTagStr      = "!!str"
	yamlTagBool     = "!!bool"
	yamlTagInt      = "!!int"
	yamlTagNull     = "!!null"
	yamlTagMerge    = "!!merge"
	mergeKey        = "<<"
	msgMustBeMap    = "%s must be a map"
	keyValuePairLen = 2
)

// documentLinePattern matches the line number in an error from decodeSingleDocument.
var documentLinePattern = regexp.MustCompile(`\bline (\d+)\b`)

// Diagnostic describes a single rule schema or validation finding with its
// YAML source position and optional typo suggestion.
type Diagnostic struct {
	File       string `json:"file,omitempty"`
	Line       int    `json:"line,omitempty"`
	Column     int    `json:"column,omitempty"`
	Rule       string `json:"rule,omitempty"`
	Message    string `json:"message"`
	Suggestion string `json:"suggestion,omitempty"`
}

// String formats the diagnostic as "file:line:col: rule \"name\": message (did you mean \"x\"?)".
func (d Diagnostic) String() string {
	var parts []string
	if loc := formatDiagnosticLocation(d.File, d.Line, d.Column); loc != "" {
		parts = append(parts, loc+":")
	}
	if d.Rule != "" {
		parts = append(parts, fmt.Sprintf("rule %q:", d.Rule))
	}
	msg := d.Message
	if d.Suggestion != "" {
		msg = fmt.Sprintf("%s (did you mean %q?)", msg, d.Suggestion)
	}
	parts = append(parts, msg)
	return strings.Join(parts, " ")
}

func formatDiagnosticLocation(file string, line, col int) string {
	switch {
	case file != "" && line > 0 && col > 0:
		return fmt.Sprintf("%s:%d:%d", file, line, col)
	case file != "" && line > 0:
		return fmt.Sprintf("%s:%d", file, line)
	case file != "":
		return file
	case line > 0 && col > 0:
		return fmt.Sprintf("line %d:%d", line, col)
	case line > 0:
		return fmt.Sprintf("line %d", line)
	default:
		return ""
	}
}

// Lint validates a rule YAML file without a filename and returns all findings.
func Lint(data []byte) []Diagnostic {
	return LintFile("", data)
}

// LintFile validates a rule YAML document and returns every structural, schema,
// and rule-constructor diagnostic with line/column locations.
func LintFile(file string, data []byte) []Diagnostic {
	l := &fileLinter{file: file}
	root, err := decodeSingleDocument(data)
	if err != nil {
		l.add(documentErrorLine(err), 0, "", err.Error(), "")
		return l.diags
	}
	if len(root.Content) == 0 {
		return nil
	}

	doc := resolveAlias(root.Content[0])
	if doc.Kind != yaml.MappingNode {
		l.addNode(doc, "", "rule file root must be a mapping", "")
		return l.diags
	}

	seen := make(map[string]struct{})
	for i := 0; i+1 < len(doc.Content); i += keyValuePairLen {
		k, v := doc.Content[i], resolveAlias(doc.Content[i+1])
		if k.Kind != yaml.ScalarNode || k.Tag != yamlTagStr {
			l.addNode(k, "", "rule file mapping keys must be strings", "")
			continue
		}
		name := k.Value
		if _, dup := seen[name]; dup {
			l.addNode(k, "", fmt.Sprintf("mapping key %q already defined", name), "")
			continue
		}
		seen[name] = struct{}{}

		if name == keyVersion {
			l.lintTopVersion(v)
			continue
		}
		l.lintRuleEntry(name, k, v)
	}
	return l.diags
}

// documentErrorLine returns the line that err names. Some YAML errors, such as
// an unknown anchor, name no line and are reported on the first one.
func documentErrorLine(err error) int {
	m := documentLinePattern.FindStringSubmatch(err.Error())
	if m == nil {
		return 1
	}
	line, convErr := strconv.Atoi(m[1])
	if convErr != nil {
		return 1
	}
	return line
}

type fileLinter struct {
	file  string
	diags []Diagnostic
}

func (l *fileLinter) add(line, col int, ruleName, msg, suggestion string) {
	l.diags = append(l.diags, Diagnostic{
		File:       l.file,
		Line:       line,
		Column:     col,
		Rule:       ruleName,
		Message:    msg,
		Suggestion: suggestion,
	})
}

func (l *fileLinter) addNode(node *yaml.Node, ruleName, msg, suggestion string) {
	if node == nil {
		l.add(0, 0, ruleName, msg, suggestion)
		return
	}
	l.add(node.Line, node.Column, ruleName, msg, suggestion)
}

func (l *fileLinter) lintTopVersion(val *yaml.Node) {
	if val.Kind != yaml.ScalarNode || val.Tag != yamlTagStr {
		l.addNode(val, "", "minimum otelc version must be a string", "")
		return
	}
	if !semver.IsValid(val.Value) || module.IsPseudoVersion(val.Value) {
		l.addNode(val, "", fmt.Sprintf("minimum otelc version %q is not a valid release version", val.Value), "")
	}
}

type yamlEntry struct {
	key *yaml.Node
	val *yaml.Node
}

func mappingEntries(node *yaml.Node) []yamlEntry {
	return expandMappingEntries(node, make(map[*yaml.Node]bool))
}

func expandMappingEntries(node *yaml.Node, visiting map[*yaml.Node]bool) []yamlEntry {
	resolved := resolveAlias(node)
	if resolved == nil || resolved.Kind != yaml.MappingNode || visiting[resolved] {
		return nil
	}
	visiting[resolved] = true
	defer delete(visiting, resolved)

	explicit := make([]yamlEntry, 0, len(resolved.Content)/keyValuePairLen)
	seenKeys := make(map[string]struct{})
	var mergeVals []*yaml.Node
	for i := 0; i+1 < len(resolved.Content); i += keyValuePairLen {
		k, v := resolved.Content[i], resolved.Content[i+1]
		if isMergeKey(k) {
			mergeVals = append(mergeVals, v)
			continue
		}
		explicit = append(explicit, yamlEntry{key: k, val: v})
		if k.Kind == yaml.ScalarNode {
			seenKeys[k.Value] = struct{}{}
		}
	}
	if len(mergeVals) == 0 {
		return explicit
	}

	entries := explicit
	for _, mv := range mergeVals {
		entries = appendMergedMapping(entries, mv, seenKeys, visiting)
	}
	return entries
}

func isMergeKey(k *yaml.Node) bool {
	return k != nil && k.Kind == yaml.ScalarNode && k.Value == mergeKey && k.ShortTag() == yamlTagMerge
}

func appendMergedMapping(
	dst []yamlEntry,
	mergeVal *yaml.Node,
	seenKeys map[string]struct{},
	visiting map[*yaml.Node]bool,
) []yamlEntry {
	v := resolveAlias(mergeVal)
	if v == nil {
		return dst
	}
	switch v.Kind {
	case yaml.MappingNode:
		for _, me := range expandMappingEntries(v, visiting) {
			if me.key.Kind == yaml.ScalarNode {
				if _, exists := seenKeys[me.key.Value]; exists {
					continue
				}
				seenKeys[me.key.Value] = struct{}{}
			}
			dst = append(dst, me)
		}
	case yaml.SequenceNode:
		for _, item := range v.Content {
			itemResolved := resolveAlias(item)
			if itemResolved != nil && itemResolved.Kind == yaml.MappingNode {
				dst = appendMergedMapping(dst, itemResolved, seenKeys, visiting)
			}
		}
	case yaml.DocumentNode, yaml.ScalarNode, yaml.AliasNode:
	}
	return dst
}

type aliasVisitState uint8

const (
	aliasUnvisited aliasVisitState = iota
	aliasVisiting
	aliasVisited
)

func findCyclicAlias(node *yaml.Node) *yaml.Node {
	return detectCyclicAlias(node, nil, make(map[*yaml.Node]aliasVisitState))
}

func detectCyclicAlias(node, viaAlias *yaml.Node, state map[*yaml.Node]aliasVisitState) *yaml.Node {
	if node == nil {
		return nil
	}
	switch state[node] {
	case aliasUnvisited:
	case aliasVisiting:
		if viaAlias != nil {
			return viaAlias
		}
		return node
	case aliasVisited:
		return nil
	}
	state[node] = aliasVisiting
	if node.Kind == yaml.AliasNode {
		if cyc := detectCyclicAlias(node.Alias, node, state); cyc != nil {
			return cyc
		}
	} else {
		for _, child := range node.Content {
			if cyc := detectCyclicAlias(child, viaAlias, state); cyc != nil {
				return cyc
			}
		}
	}
	state[node] = aliasVisited
	return nil
}

func (l *fileLinter) checkDuplicateKeys(node *yaml.Node, ruleName string) {
	seen := make(map[string]struct{})
	for _, entry := range mappingEntries(node) {
		k := entry.key
		if k.Kind != yaml.ScalarNode {
			continue
		}
		if _, ok := seen[k.Value]; ok {
			l.addNode(k, ruleName, fmt.Sprintf("duplicate key %q", k.Value), "")
			continue
		}
		seen[k.Value] = struct{}{}
	}
}

func (l *fileLinter) lintRuleEntry(name string, ruleKey, ruleVal *yaml.Node) {
	beforeCount := len(l.diags)
	if cyc := findCyclicAlias(ruleVal); cyc != nil {
		l.addNode(cyc, name, fmt.Sprintf("cyclic YAML alias %q", cyc.Value), "")
		return
	}
	if ruleVal.Kind != yaml.MappingNode {
		l.addNode(ruleVal, name, "rule definition must be a mapping", "")
		return
	}

	l.checkDuplicateKeys(ruleVal, name)
	entries := mappingEntries(ruleVal)
	byKey := indexEntries(entries)

	_, hasWhere := byKey[keyWhere]
	_, hasDo := byKey[keyDo]
	if hasWhere || hasDo {
		l.lintStructuredRule(name, ruleKey, entries, byKey)
	}

	if len(l.diags) > beforeCount {
		// Avoid cascading constructor errors after structural typos in the same rule.
		return
	}

	entry := Entry{Name: name, Node: *ruleVal}
	if _, err := entry.rules(); err != nil {
		msg := stripLinePrefix(err.Error(), name)
		errNode := locateErrorNode(ruleKey, byKey, err.Error())
		l.addNode(errNode, name, msg, "")
	}
}

func indexEntries(entries []yamlEntry) map[string]yamlEntry {
	m := make(map[string]yamlEntry, len(entries))
	for _, e := range entries {
		if e.key.Kind == yaml.ScalarNode {
			m[e.key.Value] = e
		}
	}
	return m
}

func (l *fileLinter) lintStructuredRule(
	ruleName string,
	ruleKey *yaml.Node,
	entries []yamlEntry,
	byKey map[string]yamlEntry,
) {
	l.lintTopLevelRuleKeys(ruleName, entries)

	if impEntry, ok := byKey[keyImports]; ok {
		l.lintImportsNode(ruleName, impEntry.val)
	}

	var wInfo *whereScan
	if whereEntry, ok := byKey[keyWhere]; ok {
		wInfo = l.lintWhereNode(ruleName, whereEntry.val, true)
	}

	doEntry, hasDo := byKey[keyDo]
	if !hasDo {
		l.addNode(ruleKey, ruleName, "structured rule is missing do", "")
		return
	}

	mods := l.lintDoNode(ruleName, doEntry.val)
	if reqEntry, ok := byKey[keyRequired]; ok {
		l.lintRequired(ruleName, reqEntry, mods)
	}
	if wInfo != nil {
		l.lintWhereModifierCompat(ruleName, wInfo, mods)
	} else {
		l.lintModsWithoutWhere(ruleName, mods)
	}
}

func (l *fileLinter) lintRequired(ruleName string, entry yamlEntry, mods []parsedModifier) {
	compatible := true
	for _, mod := range mods {
		if !acceptsRequired(mod.name) {
			l.addNode(entry.key, ruleName, fmt.Sprintf("modifier %q does not accept required", mod.name), "")
			compatible = false
		}
	}
	if !compatible {
		return
	}
	resolved := resolveAlias(entry.val)
	if resolved.Kind != yaml.ScalarNode || resolved.Tag != yamlTagBool {
		l.addNode(resolved, ruleName, "required must be a boolean", "")
	}
}

func (l *fileLinter) lintTopLevelRuleKeys(ruleName string, entries []yamlEntry) {
	for _, entry := range entries {
		k := entry.key
		if k.Kind != yaml.ScalarNode || k.Tag != yamlTagStr {
			l.addNode(k, ruleName, "rule keys must be strings", "")
			continue
		}
		name := k.Value
		if name == orderField {
			l.addNode(k, ruleName, "order must be set on a do modifier, not at the top level of the rule", "")
			continue
		}
		if isValidTopLevelKey(name) {
			continue
		}
		switch {
		case isValidSelector(name):
			l.addNode(k, ruleName, fmt.Sprintf("selector %q must be nested inside where, not top-level", name), "")
		case isValidModifier(name):
			l.addNode(k, ruleName, fmt.Sprintf("modifier %q must be nested inside do, not top-level", name), "")
		case isModifierPayloadKey(name):
			l.addNode(k, ruleName, fmt.Sprintf("modifier field %q must be nested inside do, not top-level", name), "")
		default:
			l.addNode(k, ruleName, fmt.Sprintf("unknown rule key %q", name), suggestName(name, allTopLevelKeys()))
		}
	}
}

func (l *fileLinter) lintImportsNode(ruleName string, node *yaml.Node) {
	resolved := resolveAlias(node)
	if resolved.Kind == yaml.ScalarNode && resolved.Tag == yamlTagNull {
		return
	}
	if resolved.Kind != yaml.MappingNode {
		l.addNode(resolved, ruleName, fmt.Sprintf(msgMustBeMap, keyImports), "")
		return
	}
	l.checkDuplicateKeys(resolved, ruleName)
	for _, e := range mappingEntries(resolved) {
		val := resolveAlias(e.val)
		if val.Kind != yaml.ScalarNode || val.Tag != yamlTagStr || strings.TrimSpace(val.Value) == "" {
			l.addNode(e.key, ruleName, fmt.Sprintf("imports[%q] must be a non-empty string", e.key.Value), "")
		}
	}
}

type whereScan struct {
	topSelectors  map[string]*yaml.Node
	allSelectors  map[string]*yaml.Node
	hasCombinator bool
	hasUnknown    bool
}

func (l *fileLinter) lintWhereNode(ruleName string, node *yaml.Node, rootWhere bool) *whereScan {
	scan := &whereScan{
		topSelectors: make(map[string]*yaml.Node),
		allSelectors: make(map[string]*yaml.Node),
	}
	resolved := resolveAlias(node)
	if resolved.Kind != yaml.MappingNode {
		l.addNode(resolved, ruleName, "where must be a map", "")
		return scan
	}
	l.checkDuplicateKeys(resolved, ruleName)
	for _, entry := range mappingEntries(resolved) {
		l.lintWhereEntry(ruleName, entry, rootWhere, scan)
	}
	return scan
}

func (l *fileLinter) lintWhereEntry(ruleName string, entry yamlEntry, rootWhere bool, scan *whereScan) {
	k, v := entry.key, resolveAlias(entry.val)
	if k.Kind != yaml.ScalarNode || k.Tag != yamlTagStr {
		l.addNode(k, ruleName, "where keys must be strings", "")
		return
	}
	key := k.Value
	switch key {
	case keyTarget, keyVersion:
		l.addNode(k, ruleName, fmt.Sprintf("%s must be top-level, not inside where", key), "")
		return
	case whereFile:
		l.lintWhereFileNode(ruleName, v)
		return
	case combAllOf, combOneOf:
		scan.hasCombinator = true
		l.lintWhereCombinatorList(ruleName, key, v, scan)
		return
	case combNot:
		scan.hasCombinator = true
		sub := l.lintWhereNode(ruleName, v, false)
		if sub.hasUnknown {
			scan.hasUnknown = true
		}
		mergeSelectors(scan.allSelectors, sub.allSelectors)
		return
	}

	if !isValidSelector(key) {
		scan.hasUnknown = true
		if isValidModifier(key) {
			l.addNode(k, ruleName, fmt.Sprintf("modifier %q belongs inside do, not where", key), "")
			return
		}
		if isModifierPayloadKey(key) {
			l.addNode(k, ruleName, fmt.Sprintf("modifier field %q belongs inside do, not where", key), "")
			return
		}
		l.addNode(
			k,
			ruleName,
			fmt.Sprintf("unknown where selector %q", key),
			suggestName(key, validWhereSelectorStrings()),
		)
		return
	}

	if rootWhere {
		scan.topSelectors[key] = k
	}
	scan.allSelectors[key] = k
	l.lintSelectorValue(ruleName, key, v)
}

func (l *fileLinter) lintWhereCombinatorList(ruleName, key string, node *yaml.Node, parent *whereScan) {
	if node.Kind != yaml.SequenceNode {
		l.addNode(node, ruleName, fmt.Sprintf("where.%s must be a list", key), "")
		return
	}
	for _, item := range node.Content {
		sub := l.lintWhereNode(ruleName, item, false)
		if sub.hasUnknown {
			parent.hasUnknown = true
		}
		mergeSelectors(parent.allSelectors, sub.allSelectors)
	}
}

func mergeSelectors(dst, src map[string]*yaml.Node) {
	for k, n := range src {
		if _, exists := dst[k]; !exists {
			dst[k] = n
		}
	}
}

func (l *fileLinter) lintSelectorValue(ruleName, key string, val *yaml.Node) {
	if key == selStruct {
		l.lintStructSelectorValue(ruleName, val)
		return
	}
	if key != selSignature && key != selSignatureContains {
		return
	}
	if val.Kind != yaml.MappingNode {
		l.addNode(val, ruleName, fmt.Sprintf(msgMustBeMap, key), "")
		return
	}
	l.checkDuplicateKeys(val, ruleName)
	validSigKeys := signatureKeys()
	for _, e := range mappingEntries(val) {
		if !slices.Contains(validSigKeys, e.key.Value) {
			msg := fmt.Sprintf("unknown field %q in %s", e.key.Value, key)
			l.addNode(e.key, ruleName, msg, suggestName(e.key.Value, validSigKeys))
		}
	}
}

func (l *fileLinter) lintStructSelectorValue(ruleName string, val *yaml.Node) {
	switch val.Kind {
	case yaml.ScalarNode:
		if val.Tag != yamlTagStr {
			l.addNode(val, ruleName, "where.struct must be a string or a filter map", "")
			return
		}
		if strings.TrimSpace(val.Value) == "" {
			l.addNode(val, ruleName, "where.struct cannot be empty", "")
		}
	case yaml.MappingNode:
		l.lintStructSelectorMap(ruleName, val)
	case yaml.DocumentNode, yaml.SequenceNode, yaml.AliasNode:
		l.addNode(val, ruleName, "where.struct must be a string or a filter map", "")
	}
}

func (l *fileLinter) lintStructSelectorMap(ruleName string, val *yaml.Node) {
	l.checkDuplicateKeys(val, ruleName)
	entries := mappingEntries(val)
	if len(entries) == 0 {
		l.addNode(
			val,
			ruleName,
			fmt.Sprintf(
				"where.struct filter must specify at least one of %s or %s",
				structKeyExported,
				structKeyImplements,
			),
			"",
		)
		return
	}
	validKeys := structSelectorKeys()
	for _, e := range entries {
		ek, ev := e.key, resolveAlias(e.val)
		if ek.Kind != yaml.ScalarNode || ek.Tag != yamlTagStr {
			l.addNode(ek, ruleName, "where.struct filter keys must be strings", "")
			continue
		}
		switch ek.Value {
		case structKeyExported:
			if ev.Kind != yaml.ScalarNode || ev.Tag != yamlTagBool {
				l.addNode(ev, ruleName, "where.struct.exported must be a boolean", "")
			}
		case structKeyImplements:
			switch {
			case ev.Kind != yaml.ScalarNode || ev.Tag != yamlTagStr:
				l.addNode(ev, ruleName, "where.struct.implements must be a string", "")
			case strings.TrimSpace(ev.Value) == "":
				l.addNode(ev, ruleName, "where.struct.implements cannot be empty", "")
			case !isValidInterfaceName(strings.TrimSpace(ev.Value)):
				l.addNode(
					ev,
					ruleName,
					fmt.Sprintf("where.struct.implements must name an interface type as [pkg.]Name, got %q", ev.Value),
					"",
				)
			}
		default:
			msg := fmt.Sprintf("unknown field %q in where.struct", ek.Value)
			l.addNode(ek, ruleName, msg, suggestName(ek.Value, validKeys))
		}
	}
}

func (l *fileLinter) lintWhereFileNode(ruleName string, node *yaml.Node) {
	resolved := resolveAlias(node)
	if resolved.Kind != yaml.MappingNode {
		l.addNode(resolved, ruleName, "where.file must be a map", "")
		return
	}
	l.checkDuplicateKeys(resolved, ruleName)

	entries := mappingEntries(resolved)
	if len(entries) == 0 {
		l.addNode(resolved, ruleName, "where.file must specify at least one predicate", "")
		return
	}

	byKey := indexEntries(entries)
	hasComb := false
	hasLeaf := false
	for _, e := range entries {
		k, v := e.key, resolveAlias(e.val)
		if !isValidWhereFileKey(k.Value) {
			l.addNode(
				k,
				ruleName,
				fmt.Sprintf("unknown where.file predicate %q", k.Value),
				suggestName(k.Value, allWhereFileKeys()),
			)
			continue
		}
		if k.Value == combAllOf || k.Value == combOneOf || k.Value == combNot {
			hasComb = true
			l.lintWhereFileCombinator(ruleName, k, v)
		} else {
			hasLeaf = true
			l.lintWhereFileLeaf(ruleName, k.Value, v)
		}
	}

	l.checkWhereFileConflicts(ruleName, byKey, hasComb, hasLeaf)
}

func (l *fileLinter) lintWhereFileCombinator(ruleName string, keyNode, valNode *yaml.Node) {
	if keyNode.Value == combNot {
		l.lintWhereFileNode(ruleName, valNode)
		return
	}
	if valNode.Kind != yaml.SequenceNode {
		l.addNode(valNode, ruleName, fmt.Sprintf("where.file.%s must be a list", keyNode.Value), "")
		return
	}
	for _, child := range valNode.Content {
		l.lintWhereFileNode(ruleName, child)
	}
}

func (l *fileLinter) lintWhereFileLeaf(ruleName, key string, val *yaml.Node) {
	if key == fileIsTest {
		if val.Kind != yaml.ScalarNode || val.Tag != yamlTagBool {
			l.addNode(val, ruleName, "where.file.is_test must be a boolean", "")
		}
		return
	}
	if val.Kind != yaml.ScalarNode || val.Tag != yamlTagStr {
		l.addNode(val, ruleName, fmt.Sprintf("where.file.%s must be a string", key), "")
		return
	}
	if key == fileHasPackage && strings.TrimSpace(val.Value) == "" {
		l.addNode(val, ruleName, "where.file.has_package cannot be empty", "")
	}
}

func (l *fileLinter) checkWhereFileConflicts(ruleName string, byKey map[string]yamlEntry, hasComb, hasLeaf bool) {
	for _, comb := range []string{combAllOf, combOneOf, combNot} {
		e, ok := byKey[comb]
		if !ok {
			continue
		}
		otherCombCount := 0
		for _, other := range []string{combAllOf, combOneOf, combNot} {
			if other != comb {
				if _, exists := byKey[other]; exists {
					otherCombCount++
				}
			}
		}
		if hasLeaf || otherCombCount > 0 {
			l.addNode(e.key, ruleName, fmt.Sprintf("where.file.%s cannot be combined with other predicates", comb), "")
			return
		}
	}
	if !hasComb {
		if _, hasRecv := byKey[fileHasRecv]; hasRecv {
			if _, hasFunc := byKey[fileHasFunc]; !hasFunc {
				l.addNode(byKey[fileHasRecv].key, ruleName, "where.file.has_recv requires where.file.has_func", "")
			}
		}
	}
}

type parsedModifier struct {
	name string
	node *yaml.Node
}

func (l *fileLinter) lintDoNode(ruleName string, node *yaml.Node) []parsedModifier {
	resolved := resolveAlias(node)
	switch resolved.Kind {
	case yaml.SequenceNode:
		return l.lintDoSequence(ruleName, resolved)
	case yaml.MappingNode:
		return l.lintDoMap(ruleName, resolved)
	case yaml.DocumentNode, yaml.ScalarNode, yaml.AliasNode:
		l.addNode(
			resolved,
			ruleName,
			"do must be a single-key map or a non-empty list of single-key modifier objects",
			"",
		)
		return nil
	}
	return nil
}

func (l *fileLinter) lintDoSequence(ruleName string, seq *yaml.Node) []parsedModifier {
	if len(seq.Content) == 0 {
		l.addNode(seq, ruleName, "do must not be empty", "")
		return nil
	}
	mods := make([]parsedModifier, 0, len(seq.Content))
	for idx, item := range seq.Content {
		resolved := resolveAlias(item)
		if resolved.Kind != yaml.MappingNode {
			l.addNode(resolved, ruleName, fmt.Sprintf("do[%d] must be a single-key modifier object", idx), "")
			continue
		}
		l.checkDuplicateKeys(resolved, ruleName)
		entries := mappingEntries(resolved)
		if len(entries) != 1 {
			l.addNode(resolved, ruleName, fmt.Sprintf("do[%d] must contain exactly one modifier key", idx), "")
			continue
		}
		prefix := fmt.Sprintf("do[%d]: ", idx)
		if mod, ok := l.lintSingleModifier(ruleName, prefix, entries[0]); ok {
			mods = append(mods, mod)
		}
	}
	return mods
}

func (l *fileLinter) lintDoMap(ruleName string, m *yaml.Node) []parsedModifier {
	l.checkDuplicateKeys(m, ruleName)
	entries := mappingEntries(m)
	if len(entries) == 0 {
		l.addNode(m, ruleName, "do must not be empty", "")
		return nil
	}
	if len(entries) != 1 {
		l.addNode(
			m,
			ruleName,
			"do must contain exactly one modifier key when written as a map; use the sequence form for multiple modifiers",
			"",
		)
		return nil
	}
	if mod, ok := l.lintSingleModifier(ruleName, "", entries[0]); ok {
		return []parsedModifier{mod}
	}
	return nil
}

func (l *fileLinter) lintSingleModifier(ruleName, prefix string, entry yamlEntry) (parsedModifier, bool) {
	k, v := entry.key, resolveAlias(entry.val)
	if !isValidModifier(k.Value) {
		msg := fmt.Sprintf("%sunsupported modifier %q", prefix, k.Value)
		l.addNode(k, ruleName, msg, suggestName(k.Value, validModifierStrings()))
		return parsedModifier{}, false
	}
	if v.Kind != yaml.MappingNode {
		l.addNode(v, ruleName, prefix+"modifier payload must be a map", "")
		return parsedModifier{}, false
	}
	l.checkDuplicateKeys(v, ruleName)

	spec, _ := lookupModifierSchema(modifier(k.Value))
	l.lintModifierPayload(ruleName, prefix, k.Value, spec, v)
	return parsedModifier{name: k.Value, node: k}, true
}

func (l *fileLinter) lintModifierPayload(
	ruleName, prefix, modName string,
	spec modifierSchema,
	payload *yaml.Node,
) {
	for _, e := range mappingEntries(payload) {
		pk, pv := e.key, resolveAlias(e.val)
		if pk.Value == orderField {
			l.lintModifierOrder(ruleName, prefix, modName, pk, pv)
			continue
		}
		if !slices.Contains(spec.payloadKeys, pk.Value) {
			if isValidSelector(pk.Value) {
				msg := fmt.Sprintf("%sselector %q belongs inside where, not %s", prefix, pk.Value, modName)
				l.addNode(pk, ruleName, msg, "")
				continue
			}
			msg := fmt.Sprintf("%sunknown field %q in modifier %q", prefix, pk.Value, modName)
			l.addNode(pk, ruleName, msg, suggestName(pk.Value, spec.payloadKeys))
			continue
		}
		l.lintPayloadItemShapes(ruleName, pk.Value, pv)
	}
}

func (l *fileLinter) lintModifierOrder(ruleName, prefix, modName string, keyNode, valNode *yaml.Node) {
	if !acceptsOrder(modName) {
		msg := fmt.Sprintf("%smodifier %q does not accept order; only %q and %q accept it",
			prefix, modName, modifierInjectCode, modifierExpandDirective)
		l.addNode(keyNode, ruleName, msg, "")
		return
	}
	if valNode.Kind != yaml.ScalarNode || valNode.Tag != yamlTagInt {
		l.addNode(valNode, ruleName, fmt.Sprintf("%sorder must be an integer, got %v", prefix, valNode.Value), "")
	}
}

func (l *fileLinter) lintPayloadItemShapes(ruleName, fieldName string, val *yaml.Node) {
	if fieldName == fieldNames {
		l.lintStringListPayload(ruleName, fieldName, val)
		return
	}
	var validItemKeys []string
	switch fieldName {
	case fieldNewField:
		validItemKeys = structFieldKeys()
	case fieldField:
		validItemKeys = litFieldKeys()
	default:
		return
	}
	if val.Kind != yaml.SequenceNode {
		l.addNode(val, ruleName, fmt.Sprintf("%s must be a list", fieldName), "")
		return
	}
	for idx, item := range val.Content {
		itemNode := resolveAlias(item)
		if itemNode.Kind != yaml.MappingNode {
			l.addNode(itemNode, ruleName, fmt.Sprintf("%s[%d] must be a map", fieldName, idx), "")
			continue
		}
		l.checkDuplicateKeys(itemNode, ruleName)
		for _, e := range mappingEntries(itemNode) {
			if !slices.Contains(validItemKeys, e.key.Value) {
				msg := fmt.Sprintf("unknown field %q in %s[%d]", e.key.Value, fieldName, idx)
				l.addNode(e.key, ruleName, msg, suggestName(e.key.Value, validItemKeys))
			}
		}
	}
}

func (l *fileLinter) lintStringListPayload(ruleName, fieldName string, val *yaml.Node) {
	if val.Kind != yaml.SequenceNode {
		l.addNode(val, ruleName, fmt.Sprintf("%s must be a list", fieldName), "")
		return
	}
	for idx, item := range val.Content {
		itemNode := resolveAlias(item)
		if itemNode.Kind != yaml.ScalarNode || itemNode.Tag != yamlTagStr {
			l.addNode(itemNode, ruleName, fmt.Sprintf("%s[%d] must be a string", fieldName, idx), "")
		}
	}
}

func (l *fileLinter) lintWhereModifierCompat(ruleName string, w *whereScan, mods []parsedModifier) {
	for _, mod := range mods {
		spec, ok := lookupModifierSchema(modifier(mod.name))
		if !ok {
			continue
		}
		for _, sel := range selectorsInFileOrder(w.allSelectors) {
			if !slices.Contains(spec.allowedWhere, sel) {
				msg := fmt.Sprintf("where.%s is not valid with modifier %q", sel, mod.name)
				l.addNode(w.allSelectors[sel], ruleName, msg, "")
			}
		}
		if !w.hasUnknown && len(spec.requiredWhere) > 0 && !hasAnySelector(w.allSelectors, spec.requiredWhere) {
			l.addNode(mod.node, ruleName, missingRequiredSelectorMsg(mod.name, spec.requiredWhere), "")
		}
	}
}

// selectorsInFileOrder returns the selector names sorted by where they appear
// in the YAML, so diagnostics do not depend on map iteration order.
func selectorsInFileOrder(selectors map[string]*yaml.Node) []string {
	names := make([]string, 0, len(selectors))
	for name := range selectors {
		names = append(names, name)
	}
	slices.SortFunc(names, func(a, b string) int {
		na, nb := selectors[a], selectors[b]
		return cmp.Or(
			cmp.Compare(na.Line, nb.Line),
			cmp.Compare(na.Column, nb.Column),
			strings.Compare(a, b),
		)
	})
	return names
}

func (l *fileLinter) lintModsWithoutWhere(ruleName string, mods []parsedModifier) {
	for _, mod := range mods {
		spec, ok := lookupModifierSchema(modifier(mod.name))
		if ok && len(spec.requiredWhere) > 0 {
			l.addNode(mod.node, ruleName, missingRequiredSelectorMsg(mod.name, spec.requiredWhere), "")
		}
	}
}

func missingRequiredSelectorMsg(modName string, required []string) string {
	return fmt.Sprintf("modifier %q requires %s in where", modName, strings.Join(required, " or "))
}

func hasAnySelector(present map[string]*yaml.Node, candidates []string) bool {
	for _, c := range candidates {
		if _, ok := present[c]; ok {
			return true
		}
	}
	return false
}

func stripLinePrefix(msg, ruleName string) string {
	// Trim redundant "line N: " or "invalid <kind> rule \"name\": " wrapper already encoded in Diagnostic.
	for _, prefix := range []string{
		"invalid func rule ", "invalid raw rule ", "invalid call rule ",
		"invalid lit rule ", "invalid literal rule ", "invalid decl rule ",
		"invalid struct rule ", "invalid file rule ", "invalid directive rule ",
		"invalid var rule ",
	} {
		full := fmt.Sprintf("%s%q: ", prefix, ruleName)
		if _, after, ok := strings.Cut(msg, full); ok {
			return after
		}
		msg = strings.Replace(msg, "\n"+strings.TrimSpace(prefix), "", 1)
	}
	if _, rest, ok := strings.Cut(msg, "line "); ok {
		if _, afterColon, colonOK := strings.Cut(rest, ": "); colonOK {
			return afterColon
		}
	}
	return msg
}

func locateErrorNode(fallback *yaml.Node, byKey map[string]yamlEntry, msg string) *yaml.Node {
	if n := locateIndexedItemNode(byKey, msg); n != nil {
		return n
	}
	for _, key := range []string{
		keyTarget, keyVersion, selStruct, selPattern, selPlacement, selFunctionCall, selMethodCall,
		selStructLiteral, selIdentifier, selDirective, fieldReplace, fieldWrap, fieldTemplate,
		rawField, fieldLang, orderField, fieldBefore, fieldAfter, fieldField, fieldNewField, fieldNames, whereFile,
	} {
		if !strings.Contains(msg, key) {
			continue
		}
		if e, ok := byKey[key]; ok {
			return e.key
		}
		if whereEntry, hasWhere := byKey[keyWhere]; hasWhere {
			if n := findNestedKeyNode(whereEntry.val, key); n != nil {
				return n
			}
		}
		if doEntry, hasDo := byKey[keyDo]; hasDo {
			if n := findNestedKeyNode(doEntry.val, key); n != nil {
				return n
			}
		}
	}
	return fallback
}

func locateIndexedItemNode(byKey map[string]yamlEntry, msg string) *yaml.Node {
	for _, fieldKey := range []string{fieldNewField, fieldField, fieldNames} {
		_, rest, found := strings.Cut(msg, fieldKey+"[")
		if !found {
			continue
		}
		idxStr, _, closed := strings.Cut(rest, "]")
		if !closed {
			continue
		}
		itemIdx, err := strconv.Atoi(idxStr)
		if err != nil || itemIdx < 0 {
			continue
		}
		seqNode := findNestedValueNode(byKey, fieldKey)
		if seqNode == nil || seqNode.Kind != yaml.SequenceNode || itemIdx >= len(seqNode.Content) {
			continue
		}
		item := resolveAlias(seqNode.Content[itemIdx])
		for _, subKey := range litFieldKeys() {
			if strings.Contains(msg, "."+subKey) {
				if k := findNestedKeyNode(item, subKey); k != nil {
					return k
				}
			}
		}
		if strings.Contains(msg, "."+fieldType) {
			if k := findNestedKeyNode(item, fieldType); k != nil {
				return k
			}
		}
		return item
	}
	return nil
}

func findNestedValueNode(byKey map[string]yamlEntry, key string) *yaml.Node {
	if e, ok := byKey[key]; ok {
		return resolveAlias(e.val)
	}
	if doEntry, hasDo := byKey[keyDo]; hasDo {
		return findKeyValueRecursive(doEntry.val, key)
	}
	return nil
}

func findKeyValueRecursive(node *yaml.Node, key string) *yaml.Node {
	resolved := resolveAlias(node)
	if resolved == nil {
		return nil
	}
	switch resolved.Kind {
	case yaml.MappingNode:
		for _, e := range mappingEntries(resolved) {
			if e.key.Value == key {
				return resolveAlias(e.val)
			}
			if found := findKeyValueRecursive(e.val, key); found != nil {
				return found
			}
		}
	case yaml.SequenceNode:
		for _, item := range resolved.Content {
			if found := findKeyValueRecursive(item, key); found != nil {
				return found
			}
		}
	case yaml.DocumentNode, yaml.ScalarNode, yaml.AliasNode:
	}
	return nil
}

func findNestedKeyNode(node *yaml.Node, key string) *yaml.Node {
	resolved := resolveAlias(node)
	if resolved == nil {
		return nil
	}
	switch resolved.Kind {
	case yaml.MappingNode:
		for _, e := range mappingEntries(resolved) {
			if e.key.Value == key {
				return e.key
			}
			if found := findNestedKeyNode(e.val, key); found != nil {
				return found
			}
		}
	case yaml.SequenceNode:
		for _, item := range resolved.Content {
			if found := findNestedKeyNode(item, key); found != nil {
				return found
			}
		}
	case yaml.DocumentNode, yaml.ScalarNode, yaml.AliasNode:
	}
	return nil
}
