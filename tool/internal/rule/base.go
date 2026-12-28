// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package rule

import (
	"encoding/json"
	"fmt"
	"go/version"
	"iter"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"go.opentelemetry.io/otelc/tool/util"
)

// InstRule defines the interface for an instrumentation rule. Each rule
// specifies a target module and version, and has a unique name. The version
// range is optional and is used to filter rules that are applicable to the
// target module version. If the version is not specified, the rule is applicable
// to all versions of the target module. The left bound is inclusive, the right
// bound is exclusive. For example, "v1.0.0,v2.0.0" means the rule is applicable
// to the target module version range [v1.0.0, v2.0.0).
type InstRule interface {
	String() string      // The string representation of the rule
	GetName() string     // The unique name of the rule
	GetTarget() *Target  // The packages the rule applies to
	GetVersion() string  // The version range of target module if available, e.g "v1.0.0,v2.0.0"
	GetWhere() *WhereDef // Optional non-package selectors that remain after normalization
	GetOrder() int       // The order in which the rule is applied to a file, lowest first
	IsRequired() bool    // Whether the rule's target must be found and instrumented
}

// FilterDef describes file predicates nested under where.file.
//
// The file predicate model currently supports implicit all-of across top-level
// fields plus the explicit qualifier keys needed by the agreed surface. Runtime
// support remains intentionally narrow: simple leaf predicates are supported,
// while qualifier composition is validated but not yet executed.
type FilterDef struct {
	AllOf        []FilterDef `json:"all-of,omitempty"        yaml:"all-of,omitempty"`
	OneOf        []FilterDef `json:"one-of,omitempty"        yaml:"one-of,omitempty"`
	Not          *FilterDef  `json:"not,omitempty"           yaml:"not,omitempty"`
	HasFunc      string      `json:"has_func,omitempty"      yaml:"has_func,omitempty"`
	HasRecv      string      `json:"has_recv,omitempty"      yaml:"has_recv,omitempty"`
	HasDirective string      `json:"has_directive,omitempty" yaml:"has_directive,omitempty"`
	HasStruct    string      `json:"has_struct,omitempty"    yaml:"has_struct,omitempty"`
	HasPackage   string      `json:"has_package,omitempty"   yaml:"has_package,omitempty"`
	IsTest       *bool       `json:"is_test,omitempty"       yaml:"is_test,omitempty"`
}

// WhereDef carries the structured where clause after package selectors have
// been split back out to top-level target/version fields.
//
// Today the setup phase only executes where.file predicates. The remaining
// selector and qualifier fields are preserved here so the agreed syntax surface
// can be normalized now without forcing the broader internal refactor yet.
type WhereDef struct {
	File          *FilterDef     `json:"file,omitempty"           yaml:"file,omitempty"`
	AllOf         []WhereDef     `json:"all-of,omitempty"         yaml:"all-of,omitempty"`
	OneOf         []WhereDef     `json:"one-of,omitempty"         yaml:"one-of,omitempty"`
	Not           *WhereDef      `json:"not,omitempty"            yaml:"not,omitempty"`
	Func          string         `json:"func,omitempty"           yaml:"func,omitempty"`
	Recv          string         `json:"recv,omitempty"           yaml:"recv,omitempty"`
	Struct        StructSelector `json:"struct,omitzero"          yaml:"struct,omitempty"`
	StructLiteral string         `json:"struct_literal,omitempty" yaml:"struct_literal,omitempty"`
	FunctionCall  string         `json:"function_call,omitempty"  yaml:"function_call,omitempty"`
	MethodCall    string         `json:"method_call,omitempty"    yaml:"method_call,omitempty"`
	Directive     string         `json:"directive,omitempty"      yaml:"directive,omitempty"`
	Kind          string         `json:"kind,omitempty"           yaml:"kind,omitempty"`
	Identifier    string         `json:"identifier,omitempty"     yaml:"identifier,omitempty"`
}

// InstBaseRule is the base rule for all instrumentation rules.
type InstBaseRule struct {
	Name    string            `json:"name,omitempty"    yaml:"name,omitempty"`
	Target  Target            `json:"target"            yaml:"target"`
	Version string            `json:"version,omitempty" yaml:"version,omitempty"`
	Imports map[string]string `json:"imports,omitempty" yaml:"imports,omitempty"`
	Where   *WhereDef         `json:"where,omitempty"   yaml:"where,omitempty"`
	// Order is the order in which the rule is applied to a file. Rules with
	// a lower order are applied first, and rules with the same order keep
	// the order they are matched in. Only the inject_code and
	// expand_directive modifiers accept it.
	Order int `json:"order,omitempty" yaml:"order,omitempty"`
	// Required marks a rule whose target must be found and instrumented.
	Required bool `json:"required,omitempty" yaml:"required,omitempty"`
}

func (ibr *InstBaseRule) String() string      { return ibr.Name }
func (ibr *InstBaseRule) GetName() string     { return ibr.Name }
func (ibr *InstBaseRule) GetTarget() *Target  { return &ibr.Target }
func (ibr *InstBaseRule) GetVersion() string  { return ibr.Version }
func (ibr *InstBaseRule) GetWhere() *WhereDef { return ibr.Where }
func (ibr *InstBaseRule) GetOrder() int       { return ibr.Order }
func (ibr *InstBaseRule) IsRequired() bool    { return ibr.Required }

// Base returns the embedded base rule. Every rule kind promotes this method,
// so code that holds any rule kind can reach the fields all kinds share, such
// as the imports the rule declares.
func (ibr *InstBaseRule) Base() *InstBaseRule { return ibr }

// InstRuleSet represents a collection of instrumentation rules that apply to a
// single Go package within a specific module. It acts as a container for rules,
// organizing them by file and by the specific functions or structs they target.
// This structure is essential for the instrumentation process, as it allows the
// tool to efficiently locate and apply the correct rules to the source code.
type InstRuleSet struct {
	PackageName    string                          `json:"package_name"`
	ModulePath     string                          `json:"module_path"`
	CgoFileMap     map[string]string               `json:"cgo_file_map,omitempty"` // go -> cgo or cover
	RawRules       map[string][]*InstRawRule       `json:"raw_rules"`
	FuncRules      map[string][]*InstFuncRule      `json:"func_rules"`
	StructRules    map[string][]*InstStructRule    `json:"struct_rules"`
	CallRules      CallRulesByFile                 `json:"call_rules"`
	LitRules       map[string][]*InstLitRule       `json:"lit_rules"`
	DirectiveRules map[string][]*InstDirectiveRule `json:"directive_rules"`
	DeclRules      map[string][]*InstDeclRule      `json:"decl_rules"`
	FileRules      []*InstFileRule                 `json:"file_rules"`
	VarRules       []*InstVarRule                  `json:"var_rules"`
	// IgnoredCallFiles lists source files that hold a //otelc:ignore comment
	// above a call, or above a function that holds a call.
	IgnoredCallFiles []string `json:"ignored_call_files,omitempty"`
	// IsTest reports whether the set was matched against a test build of the
	// package. A go test run can compile the same import path both ways.
	IsTest bool `json:"is_test,omitempty"`
}

func NewInstRuleSet(importPath string) *InstRuleSet {
	return &InstRuleSet{
		PackageName:    "",
		ModulePath:     importPath,
		CgoFileMap:     make(map[string]string),
		RawRules:       make(map[string][]*InstRawRule),
		FuncRules:      make(map[string][]*InstFuncRule),
		StructRules:    make(map[string][]*InstStructRule),
		CallRules:      make(CallRulesByFile),
		LitRules:       make(map[string][]*InstLitRule),
		DirectiveRules: make(map[string][]*InstDirectiveRule),
		DeclRules:      make(map[string][]*InstDeclRule),
		FileRules:      make([]*InstFileRule, 0),
		VarRules:       make([]*InstVarRule, 0),
	}
}

func (irs *InstRuleSet) String() string {
	parts := []string{
		fmt.Sprintf("raw=%v", irs.RawRules),
		fmt.Sprintf("func=%v", irs.FuncRules),
		fmt.Sprintf("struct=%v", irs.StructRules),
		fmt.Sprintf("call=%v", irs.CallRules),
		fmt.Sprintf("lit=%v", irs.LitRules),
		fmt.Sprintf("directive=%v", irs.DirectiveRules),
		fmt.Sprintf("decl=%v", irs.DeclRules),
		fmt.Sprintf("file=%v", irs.FileRules),
	}
	if len(irs.VarRules) > 0 {
		parts = append(parts, fmt.Sprintf("var=%v", irs.VarRules))
	}
	return fmt.Sprintf("{%s: %s}", irs.ModulePath, strings.Join(parts, ", "))
}

func (irs *InstRuleSet) IsEmpty() bool {
	return irs == nil ||
		(len(irs.FuncRules) == 0 &&
			len(irs.StructRules) == 0 &&
			len(irs.RawRules) == 0 &&
			len(irs.CallRules) == 0 &&
			len(irs.LitRules) == 0 &&
			len(irs.DirectiveRules) == 0 &&
			len(irs.DeclRules) == 0 &&
			len(irs.FileRules) == 0 &&
			len(irs.VarRules) == 0 &&
			len(irs.IgnoredCallFiles) == 0)
}

// MaxRequiredLang returns the highest minimum Go language version required
// across all raw rules in this rule set, or an empty string if no rule specifies a language version.
func (irs *InstRuleSet) MaxRequiredLang() string {
	if irs == nil {
		return ""
	}
	var maxLang string
	for _, rawRules := range irs.RawRules {
		for _, r := range rawRules {
			if r.Lang != "" {
				if maxLang == "" || version.Compare(r.Lang, maxLang) > 0 {
					maxLang = r.Lang
				}
			}
		}
	}
	return maxLang
}

// IsInternal reports whether the rule set consists of compiler-internal
// rules (such as runtime GLS context propagation) rather than external instrumentation.
func (irs *InstRuleSet) IsInternal() bool {
	if irs == nil || irs.IsEmpty() {
		return false
	}
	for _, fr := range irs.FileRules {
		if fr.Path == util.InternalPath {
			return true
		}
	}
	for _, fr := range irs.AllFuncRules() {
		if fr.Path == util.InternalPath {
			return true
		}
	}
	return false
}

// AddRule is a generic method that adds any type of rule to the appropriate map.
// It works with any rule type that implements the InstRule interface.
func addRule[T InstRule](file string, rule T, rulesMap map[string][]T) {
	util.Assert(filepath.IsAbs(file), "file must be an absolute path")
	rulesMap[file] = append(rulesMap[file], rule)
}

func (irs *InstRuleSet) AddRawRule(file string, rule *InstRawRule) {
	addRule(file, rule, irs.RawRules)
}

func (irs *InstRuleSet) AddFuncRule(file string, rule *InstFuncRule) {
	addRule(file, rule, irs.FuncRules)
}

func (irs *InstRuleSet) AddStructRule(file string, rule *InstStructRule) {
	addRule(file, rule, irs.StructRules)
}

func (irs *InstRuleSet) AddCallRule(file string, rule *InstCallRule) {
	addRule(file, rule, irs.CallRules)
}

func (irs *InstRuleSet) AddLitRule(file string, rule *InstLitRule) {
	addRule(file, rule, irs.LitRules)
}

func (irs *InstRuleSet) AddDirectiveRule(file string, rule *InstDirectiveRule) {
	addRule(file, rule, irs.DirectiveRules)
}

func (irs *InstRuleSet) AddDeclRule(file string, rule *InstDeclRule) {
	addRule(file, rule, irs.DeclRules)
}

// AddIgnoredCallFile records that file holds a //otelc:ignore comment above
// a call, or above a function that holds a call.
func (irs *InstRuleSet) AddIgnoredCallFile(file string) {
	util.Assert(filepath.IsAbs(file), "file must be an absolute path")
	irs.IgnoredCallFiles = append(irs.IgnoredCallFiles, file)
}

func (irs *InstRuleSet) AddFileRule(rule *InstFileRule) {
	irs.FileRules = append(irs.FileRules, rule)
}

func (irs *InstRuleSet) AddVarRule(rule *InstVarRule) {
	irs.VarRules = append(irs.VarRules, rule)
}

// Merge adds the rules of other to irs, after the rules irs already has. Both
// sets must be for the same package compile. Merge adds a rule only once for a
// file, so a rule that both sets have is applied once.
func (irs *InstRuleSet) Merge(other *InstRuleSet) {
	util.Assert(irs.ModulePath == other.ModulePath && irs.IsTest == other.IsTest,
		"rule sets of different compiles cannot be merged")
	if irs.PackageName == "" {
		irs.PackageName = other.PackageName
	}
	if irs.CgoFileMap == nil && len(other.CgoFileMap) > 0 {
		irs.CgoFileMap = make(map[string]string, len(other.CgoFileMap))
	}
	for file, cgoFile := range other.CgoFileMap {
		if _, ok := irs.CgoFileMap[file]; !ok {
			irs.CgoFileMap[file] = cgoFile
		}
	}

	irs.RawRules = mergeRuleMap(irs.RawRules, other.RawRules)
	irs.FuncRules = mergeRuleMap(irs.FuncRules, other.FuncRules)
	irs.StructRules = mergeRuleMap(irs.StructRules, other.StructRules)
	irs.CallRules = mergeRuleMap(irs.CallRules, other.CallRules)
	irs.LitRules = mergeRuleMap(irs.LitRules, other.LitRules)
	irs.DirectiveRules = mergeRuleMap(irs.DirectiveRules, other.DirectiveRules)
	irs.DeclRules = mergeRuleMap(irs.DeclRules, other.DeclRules)
	irs.FileRules = appendNewRules(irs.FileRules, other.FileRules)
	irs.VarRules = appendNewRules(irs.VarRules, other.VarRules)
	for _, file := range other.IgnoredCallFiles {
		if !slices.Contains(irs.IgnoredCallFiles, file) {
			irs.IgnoredCallFiles = append(irs.IgnoredCallFiles, file)
		}
	}
}

// mergeRuleMap adds the rules of src to dst, file by file, and returns dst.
func mergeRuleMap[T InstRule](dst, src map[string][]T) map[string][]T {
	if dst == nil && len(src) > 0 {
		dst = make(map[string][]T, len(src))
	}
	for file, rules := range src {
		dst[file] = appendNewRules(dst[file], rules)
	}
	return dst
}

// appendNewRules appends to dst the rules of src that dst does not have.
// Two rules are the same when their JSON encodings are equal, because the
// instrument phase reads the rules from that encoding.
func appendNewRules[T InstRule](dst, src []T) []T {
	seen := make(map[string]bool, len(dst)+len(src))
	key := func(r T) string {
		data, err := json.Marshal(r)
		// Setup writes the same rules to matched.json, so they always encode.
		util.Assert(err == nil, "encoding a rule")
		return string(data)
	}
	for _, r := range dst {
		seen[key(r)] = true
	}
	for _, r := range src {
		k := key(r)
		if seen[k] {
			continue
		}
		seen[k] = true
		dst = append(dst, r)
	}
	return dst
}

// AllRules returns every rule in the set in a stable order. Rule maps are
// traversed by sorted source file, with rule kinds visited in a fixed order.
func (irs *InstRuleSet) AllRules() iter.Seq[InstRule] {
	return func(yield func(InstRule) bool) {
		if irs == nil {
			return
		}
		if !yieldRuleMap(irs.RawRules, yield) ||
			!yieldRuleMap(irs.FuncRules, yield) ||
			!yieldRuleMap(irs.StructRules, yield) ||
			!yieldRuleMap(irs.CallRules, yield) ||
			!yieldRuleMap(irs.LitRules, yield) ||
			!yieldRuleMap(irs.DirectiveRules, yield) ||
			!yieldRuleMap(irs.DeclRules, yield) {
			return
		}
		for _, r := range irs.FileRules {
			if !yield(r) {
				return
			}
		}
		for _, r := range irs.VarRules {
			if !yield(r) {
				return
			}
		}
	}
}

// SourceFiles returns every target source file path recorded on the rule set in
// a stable order, covering non-empty VarRules targets and file-keyed rule maps.
func (irs *InstRuleSet) SourceFiles() iter.Seq[string] {
	return func(yield func(string) bool) {
		if irs == nil {
			return
		}
		for _, vr := range irs.VarRules {
			if vr != nil && vr.TargetFile != "" && !yield(vr.TargetFile) {
				return
			}
		}
		if !yieldMapKeys(irs.RawRules, yield) ||
			!yieldMapKeys(irs.FuncRules, yield) ||
			!yieldMapKeys(irs.StructRules, yield) ||
			!yieldMapKeys(irs.CallRules, yield) ||
			!yieldMapKeys(irs.LitRules, yield) ||
			!yieldMapKeys(irs.DirectiveRules, yield) ||
			!yieldMapKeys(irs.DeclRules, yield) {
			return
		}
	}
}

func yieldMapKeys[T any](rulesByFile map[string][]T, yield func(string) bool) bool {
	for _, file := range slices.Sorted(maps.Keys(rulesByFile)) {
		if !yield(file) {
			return false
		}
	}
	return true
}

func (irs *InstRuleSet) SetPackageName(name string) {
	util.Assert(name != "", "package name is empty")
	irs.PackageName = name
}

// SetCgoFileMap sets the CGO file mapping for this rule set.
func (irs *InstRuleSet) SetCgoFileMap(cgoFiles map[string]string) {
	irs.CgoFileMap = cgoFiles
}

// allRules flattens a per-file rule map into one slice, visiting files in
// sorted order so the result does not depend on map iteration order.
func allRules[T InstRule](rulesByFile map[string][]T) []T {
	n := 0
	for _, rules := range rulesByFile {
		n += len(rules)
	}
	rules := make([]T, 0, n)
	for _, file := range slices.Sorted(maps.Keys(rulesByFile)) {
		rules = append(rules, rulesByFile[file]...)
	}
	return rules
}

func yieldRuleMap[T InstRule](rulesByFile map[string][]T, yield func(InstRule) bool) bool {
	for _, r := range allRules(rulesByFile) {
		if !yield(r) {
			return false
		}
	}
	return true
}

// AllFuncRules returns all function rules from the rule set as a flat slice,
// ordered by the source file each rule matched.
func (irs *InstRuleSet) AllFuncRules() []*InstFuncRule {
	return allRules(irs.FuncRules)
}

// AnySetHasIgnoredCallFiles reports whether any rule set in sets records a
// //otelc:ignore comment above a call, or above a function that holds a call.
func AnySetHasIgnoredCallFiles(sets []*InstRuleSet) bool {
	for _, set := range sets {
		if len(set.IgnoredCallFiles) > 0 {
			return true
		}
	}
	return false
}

// AllStructRules returns all struct rules from the rule set as a flat slice,
// ordered by the source file each rule matched.
func (irs *InstRuleSet) AllStructRules() []*InstStructRule {
	return allRules(irs.StructRules)
}
