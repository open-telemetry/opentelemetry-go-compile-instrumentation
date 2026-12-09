// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package configuration

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

func TestParseApplicationConfigurationRejectsAliasAmplification(t *testing.T) {
	data := []byte("file_format: '1.2'\ninstrumentation/development:\n  ignored:\n")
	const levels = 8
	const width = 9
	for level := range levels {
		value := "value"
		if level > 0 {
			value = fmt.Sprintf("*level%d", level-1)
		}
		items := strings.TrimSuffix(strings.Repeat(value+", ", width), ", ")
		data = fmt.Appendf(data, "    level%d: &level%d [%s]\n", level, level, items)
	}

	_, err := ParseApplicationConfiguration(data, "aliases.yaml")

	require.ErrorContains(t, err, "document contains excessive aliasing")
	require.ErrorContains(t, err, "aliases.yaml")
	assert.NotContains(t, err.Error(), "cyclic YAML alias", "the alias graph is acyclic")
}

func TestYAMLValidationHandlesDeepSharedGraphs(t *testing.T) {
	// Each level shares its child twice. Expanding all paths would require
	// billions of visits, even though the graph itself is small.
	type branch struct {
		Left  *branch `yaml:"left"`
		Right *branch `yaml:"right"`
	}
	node := &yaml.Node{Kind: yaml.MappingNode}
	const depth = 32
	for range depth {
		node = &yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{
			{Kind: yaml.ScalarNode, Tag: "!!str", Value: "left"},
			{Kind: yaml.AliasNode, Alias: node},
			{Kind: yaml.ScalarNode, Tag: "!!str", Value: "right"},
			{Kind: yaml.AliasNode, Alias: node},
		}}
	}

	require.NoError(t, rejectDuplicateYAMLKeys(node, "shared.yaml"))
	require.NoError(t, validateYAMLFields(node, reflect.TypeFor[branch](), "shared.yaml", ""))
}

func TestParseApplicationConfigurationChecksSharedNodesForEachSDKType(t *testing.T) {
	_, err := ParseApplicationConfiguration([]byte(`file_format: "1.2"
attribute_limits: &limits
  attribute_count_limit: 1
resource: *limits
`), "types.yaml")

	require.ErrorContains(t, err, `unsupported field "attribute_count_limit"`)
	require.ErrorContains(t, err, "types.yaml:3:3:")
	require.ErrorContains(t, err, "resource.attribute_count_limit")
}

func TestValidateApplicationOptionsPreservesSharedAliasValues(t *testing.T) {
	app, err := ParseApplicationConfiguration([]byte(`file_format: "1.2"
instrumentation/development:
  go:
    sample:
      labels:
        base: &base [first, second]
        left: &pair [*base, *base]
        right: *pair
`), "shared.yaml")
	require.NoError(t, err)

	validated, err := ValidateApplicationOptions(app, []Entry{{Name: "go.sample.labels", Type: mapType}}, nil)

	require.NoError(t, err)
	base := []any{"first", "second"}
	pair := []any{base, base}
	assert.Equal(t, map[string]any{"base": base, "left": pair, "right": pair},
		validated.ResolvedValues["go.sample.labels"])
}

func TestParseApplicationConfigurationPreservesAliasedStructuralErrors(t *testing.T) {
	for _, test := range []struct {
		name     string
		mapping  string
		location string
		message  string
	}{
		{
			name:     "duplicate key",
			mapping:  "      enabled: true\n      enabled: false\n",
			location: "errors.yaml:6:7:",
			message:  `duplicate key "enabled" (first declared at line 5)`,
		},
		{
			name:     "non-string key",
			mapping:  "      1: value\n",
			location: "errors.yaml:5:7:",
			message:  "mapping keys must be strings",
		},
		{
			name:     "merge key",
			mapping:  "      <<: {enabled: true}\n",
			location: "errors.yaml:5:7:",
			message:  "mapping keys must be strings",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			data := "file_format: '1.2'\ninstrumentation/development:\n  go:\n    ignored: &options\n" +
				test.mapping + "    copy: *options\n"

			_, err := ParseApplicationConfiguration([]byte(data), "errors.yaml")

			require.ErrorContains(t, err, test.message)
			require.ErrorContains(t, err, test.location)
			require.ErrorContains(t, err, "instrumentation/development.go.ignored")
		})
	}
}
