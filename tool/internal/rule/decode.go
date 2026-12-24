// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package rule

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"

	"go.yaml.in/yaml/v3"

	"go.opentelemetry.io/otelc/tool/ex"
)

// unknownFieldPattern matches yaml.v3's KnownFields diagnostic:
// "line <N>: field <name> not found in type <pkg>.<Type>".
var unknownFieldPattern = regexp.MustCompile(`^(line \d+: )?field (\S+) not found in type ([^\s]+)$`)

var decodeLinePattern = regexp.MustCompile(`^line \d+: `)

// decodeRuleYAML unmarshals YAML data into dst using KnownFields(true) so typos
// or unsupported keys inside rule payloads and nested filter blocks fail fast
// instead of being silently discarded. Empty inputs are treated as a no-op,
// matching yaml.Unmarshal.
func decodeRuleYAML(data []byte, dst any) error {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	err := dec.Decode(dst)
	if err != nil && !errors.Is(err, io.EOF) {
		return formatYAMLDecodeError(err)
	}
	return nil
}

func formatYAMLDecodeError(err error) error {
	typeErr, ok := errors.AsType[*yaml.TypeError](err)
	if !ok {
		return ex.Wrap(err)
	}

	return &decodeError{messages: typeErr.Errors}
}

type decodeError struct {
	messages []string
}

func (e *decodeError) Error() string {
	formatted := make([]string, len(e.messages))
	for i, msg := range e.messages {
		formatted[i] = annotateUnknownField(msg)
	}
	return strings.Join(formatted, "\n")
}

func annotateUnknownField(msg string) string {
	m := unknownFieldPattern.FindStringSubmatch(msg)
	if m == nil {
		return msg
	}
	field, typeName := m[2], m[3]
	candidates := knownYAMLFieldsForType(typeName)
	if len(candidates) == 0 {
		return msg
	}
	suggestion := suggestName(field, candidates)
	if suggestion == "" {
		return msg
	}
	return fmt.Sprintf("%s (did you mean %q?)", msg, suggestion)
}

func knownYAMLFieldsForType(typeName string) []string {
	base := []string{keyName, keyTarget, keyVersion, keyImports, keyWhere, orderField, keyRequired}
	switch {
	case strings.HasSuffix(typeName, ".InstFuncRule"):
		return append(base,
			selFunc, selRecv, fieldBefore, fieldAfter, fieldPath,
			selSignature, selSignatureContains, selResult, selLastResult, selParam,
			selParamImplements, selResultImplements, selLastResultImplements,
		)
	case strings.HasSuffix(typeName, ".InstRawRule"):
		return append(base,
			selFunc, selRecv, selKind, rawField, selPattern, selPlacement,
			selSignature, selSignatureContains, selResult, selLastResult, selParam, fieldLang,
		)
	case strings.HasSuffix(typeName, ".InstCallRule"):
		return append(base, selFunctionCall, selMethodCall, fieldReplace, fieldAppendArgs, fieldVariadicType)
	case strings.HasSuffix(typeName, ".InstLitRule"):
		return append(base, selStructLiteral, fieldField, fieldPointer, fieldValue)
	case strings.HasSuffix(typeName, ".InstDeclRule"):
		return append(base, selKind, selIdentifier, fieldReplace, fieldWrap)
	case strings.HasSuffix(typeName, ".InstStructRule"):
		return append(base, selStruct, fieldNewField)
	case strings.HasSuffix(typeName, ".InstFileRule"):
		return append(base, whereFile, fieldPath, fieldLinks)
	case strings.HasSuffix(typeName, ".InstDirectiveRule"):
		return append(base, selDirective, fieldTemplate)
	case strings.HasSuffix(typeName, ".InstVarRule"):
		return []string{keyName, keyTarget, keyVersion, keyImports, keyWhere, fieldNames}
	case strings.HasSuffix(typeName, ".FilterDef"):
		return allWhereFileKeys()
	case strings.HasSuffix(typeName, ".WhereDef"):
		return validWhereSelectorStrings()
	case strings.HasSuffix(typeName, ".FuncSignature"):
		return signatureKeys()
	case strings.HasSuffix(typeName, ".InstStructField"):
		return structFieldKeys()
	case strings.HasSuffix(typeName, ".InstLitField"):
		return litFieldKeys()
	default:
		return nil
	}
}
