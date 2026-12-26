// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package otelschema

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

func TestParseYAMLEnvSubstitution(t *testing.T) {
	t.Setenv("OTELSCHEMA_TEST_FORMAT", "1.2")
	t.Setenv("OTELSCHEMA_TEST_ENDPOINT", "http://collector:4318")
	t.Setenv("OTELSCHEMA_TEST_DISABLED", "true")

	cfg, err := ParseYAML([]byte(`
file_format: "${OTELSCHEMA_TEST_FORMAT}"
disabled: ${env:OTELSCHEMA_TEST_DISABLED}
tracer_provider:
  processors:
    - batch:
        exporter:
          otlp_http:
            endpoint: ${OTELSCHEMA_TEST_ENDPOINT}
`))
	require.NoError(t, err)
	assert.Equal(t, "1.2", cfg.FileFormat)
	require.NotNil(t, cfg.Disabled)
	assert.True(t, *cfg.Disabled)
	require.NotNil(t, cfg.TracerProvider)
	require.Len(t, cfg.TracerProvider.Processors, 1)
	require.NotNil(t, cfg.TracerProvider.Processors[0].Batch)
	require.NotNil(t, cfg.TracerProvider.Processors[0].Batch.Exporter.OTLPHttp)
	require.NotNil(t, cfg.TracerProvider.Processors[0].Batch.Exporter.OTLPHttp.Endpoint)
	assert.Equal(t, "http://collector:4318", *cfg.TracerProvider.Processors[0].Batch.Exporter.OTLPHttp.Endpoint)
}

func TestParseYAMLEnvDefault(t *testing.T) {
	t.Setenv("OTELSCHEMA_UNSET_FORMAT", "")
	t.Setenv("OTELSCHEMA_UNSET_VAL", "")
	t.Setenv("OTELSCHEMA_SET_VAR", "from-env")

	cfg, err := ParseYAML([]byte(`
file_format: "${OTELSCHEMA_UNSET_FORMAT:-1.2}"
resource:
  attributes:
    - name: fallback
      value: "${OTELSCHEMA_UNSET_VAL:-default-$$val}"
    - name: present
      value: "${OTELSCHEMA_SET_VAR:-ignored-default}"
`))
	require.NoError(t, err)
	assert.Equal(t, "1.2", cfg.FileFormat)
	require.NotNil(t, cfg.Resource)
	require.Len(t, cfg.Resource.Attributes, 2)
	assert.Equal(t, "default-$val", cfg.Resource.Attributes[0].Value)
	assert.Equal(t, "from-env", cfg.Resource.Attributes[1].Value)
}

func TestParseYAMLDoubleDollarEscaping(t *testing.T) {
	t.Setenv("OTELSCHEMA_INNER", "expanded")

	cfg, err := ParseYAML([]byte(`
file_format: "1.2"
resource:
  attributes:
    - name: escaped_var
      value: "$${OTELSCHEMA_INNER}"
    - name: escaped_literal
      value: "$$literal"
    - name: escaped_with_nested_default
      value: "$${OTELSCHEMA_INNER:-${OTELSCHEMA_INNER}}"
`))
	require.NoError(t, err)
	require.NotNil(t, cfg.Resource)
	require.Len(t, cfg.Resource.Attributes, 3)
	assert.Equal(t, "${OTELSCHEMA_INNER}", cfg.Resource.Attributes[0].Value)
	assert.Equal(t, "$literal", cfg.Resource.Attributes[1].Value)
	assert.Equal(t, "${OTELSCHEMA_INNER:-expanded}", cfg.Resource.Attributes[2].Value)
}

func TestParseYAMLInvalidEnvVarNamesAndTypes(t *testing.T) {
	t.Run("colon in variable name", func(t *testing.T) {
		_, err := ParseYAML([]byte(`
file_format: "1.2"
resource:
  attributes:
    - name: bad
      value: "${BAD:NAME}"
`))
		require.ErrorContains(t, err, "invalid environment variable name: BAD:NAME")
	})

	t.Run("dash without colon in variable name", func(t *testing.T) {
		_, err := ParseYAML([]byte(`
file_format: "1.2"
resource:
  attributes:
    - name: bad
      value: "${BAD-NAME}"
`))
		require.ErrorContains(t, err, "invalid environment variable name: BAD-NAME")
	})

	t.Run("unsupported non-scalar env value", func(t *testing.T) {
		t.Setenv("OTELSCHEMA_BAD_YAML", "[a, b]")
		_, err := ParseYAML([]byte(`
file_format: "1.2"
resource:
  attributes:
    - name: bad
      value: ${OTELSCHEMA_BAD_YAML}
`))
		require.ErrorContains(t, err, "invalid value type")
	})

	t.Run("error preserved when later match succeeds", func(t *testing.T) {
		t.Setenv("HOME", "/home/test")
		_, err := ParseYAML([]byte("a: \"${BAD:NAME}\"\nb: \"${HOME}\"\n"))
		require.ErrorContains(t, err, "invalid environment variable name: BAD:NAME")
	})
}

func TestParseYAMLValidationErrors(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantErr string
	}{
		{
			name:    "missing file_format",
			input:   "disabled: false\n",
			wantErr: "field file_format",
		},
		{
			name: "missing batch span processor exporter",
			input: `
file_format: "1.2"
tracer_provider:
  processors:
    - batch:
        schedule_delay: 100
`,
			wantErr: "field exporter",
		},
		{
			name: "negative batch span processor export timeout",
			input: `
file_format: "1.2"
tracer_provider:
  processors:
    - batch:
        export_timeout: -1
        exporter:
          console: {}
`,
			wantErr: "field export_timeout: must be >= 0",
		},
		{
			name: "non-positive batch span processor max queue size",
			input: `
file_format: "1.2"
tracer_provider:
  processors:
    - batch:
        max_queue_size: 0
        exporter:
          console: {}
`,
			wantErr: "field max_queue_size: must be > 0",
		},
		{
			name: "invalid attribute type",
			input: `
file_format: "1.2"
resource:
  attributes:
    - name: attr
      value: "v"
      type: invalid_type
`,
			wantErr: "invalid config: unexpected value type",
		},
		{
			name: "invalid instrument type in view selector",
			input: `
file_format: "1.2"
meter_provider:
  views:
    - selector:
        instrument_type: not_an_instrument
`,
			wantErr: "invalid config: invalid selector",
		},
		{
			name: "invalid histogram aggregation",
			input: `
file_format: "1.2"
meter_provider:
  readers:
    - periodic:
        exporter:
          otlp_http:
            endpoint: http://localhost:4318
            default_histogram_aggregation: not_an_aggregation
`,
			wantErr: "invalid config: invalid histogram aggregation",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseYAML([]byte(tc.input))
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

type unmarshalCase[T any] struct {
	name    string
	input   string
	want    T
	wantErr error
}

func runUnmarshalTests[T any](t *testing.T, tests []unmarshalCase[T]) {
	t.Helper()
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var got T
			err := yaml.Unmarshal([]byte(tc.input), &got)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestHasYAMLMapKey(t *testing.T) {
	assert.False(t, hasYAMLMapKey(nil, "a"))
	assert.False(t, hasYAMLMapKey(&yaml.Node{Kind: yaml.ScalarNode, Value: "a"}, "a"))

	var doc yaml.Node
	require.NoError(t, yaml.Unmarshal([]byte("foo: bar\nbaz: qux\n"), &doc))
	require.Len(t, doc.Content, 1)
	assert.True(t, hasYAMLMapKey(doc.Content[0], "foo"))
	assert.True(t, hasYAMLMapKey(doc.Content[0], "baz"))
	assert.False(t, hasYAMLMapKey(doc.Content[0], "missing"))
}

func TestUnmarshalExperimentalResourceDetector(t *testing.T) {
	runUnmarshalTests(t, []unmarshalCase[ExperimentalResourceDetector]{
		{
			name:    "decode error",
			input:   `"invalid"`,
			wantErr: newErrUnmarshal(&ExperimentalResourceDetector{}),
		},
		{
			name:  "empty map",
			input: `{}`,
			want:  ExperimentalResourceDetector{},
		},
		{
			name: "all detectors with nil values",
			input: `
aws.ec2:
gcp:
aws.ecs:
aws.eks:
azure.vm:
container:
host:
process:
service:
`,
			want: ExperimentalResourceDetector{
				AWSEC2:    ExperimentalAWSEC2ResourceDetector{},
				GCP:       ExperimentalGCPResourceDetector{},
				AWSECS:    ExperimentalAWSECSResourceDetector{},
				AWSEKS:    ExperimentalAWSEKSResourceDetector{},
				AzureVM:   ExperimentalAzureVMResourceDetector{},
				Container: ExperimentalContainerResourceDetector{},
				Host:      ExperimentalHostResourceDetector{},
				Process:   ExperimentalProcessResourceDetector{},
				Service:   ExperimentalServiceResourceDetector{},
			},
		},
	})
}

func TestUnmarshalPushMetricExporter(t *testing.T) {
	runUnmarshalTests(t, []unmarshalCase[PushMetricExporter]{
		{
			name:    "decode error",
			input:   `"invalid"`,
			wantErr: newErrUnmarshal(&PushMetricExporter{}),
		},
		{
			name:  "console with nil value",
			input: "console:\n",
			want:  PushMetricExporter{Console: &ConsoleMetricExporter{}},
		},
		{
			name:  "console with empty map",
			input: "console: {}\n",
			want:  PushMetricExporter{Console: &ConsoleMetricExporter{}},
		},
	})
}

func TestUnmarshalOpenTelemetryConfiguration(t *testing.T) {
	runUnmarshalTests(t, []unmarshalCase[OpenTelemetryConfiguration]{
		{
			name:    "missing file_format",
			input:   "disabled: false\n",
			wantErr: newErrRequired(&OpenTelemetryConfiguration{}, "file_format"),
		},
		{
			name:    "decode error",
			input:   "file_format: \"1.2\"\ndisabled: not-a-bool\n",
			wantErr: newErrUnmarshal(&OpenTelemetryConfiguration{}),
		},
		{
			name:  "defaults applied when optional fields omitted",
			input: "file_format: \"1.2\"\n",
			want: OpenTelemetryConfiguration{
				FileFormat: "1.2",
				Disabled:   new(false),
				LogLevel:   new(SeverityNumberInfo),
			},
		},
		{
			name: "all top-level sections populated",
			input: `
file_format: "1.2"
disabled: true
log_level: debug
attribute_limits:
  attribute_count_limit: 128
logger_provider: {}
meter_provider: {}
tracer_provider: {}
propagator: {}
resource: {}
instrumentation/development: {}
`,
			want: OpenTelemetryConfiguration{
				FileFormat:                 "1.2",
				Disabled:                   new(true),
				LogLevel:                   new(SeverityNumberDebug),
				AttributeLimits:            &AttributeLimits{AttributeCountLimit: new(128)},
				LoggerProvider:             &LoggerProvider{},
				MeterProvider:              &MeterProvider{},
				TracerProvider:             &TracerProvider{},
				Propagator:                 &Propagator{},
				Resource:                   &Resource{},
				InstrumentationDevelopment: &ExperimentalInstrumentation{},
			},
		},
	})
}

func TestUnmarshalSpanAndLogRecordExporters(t *testing.T) {
	runUnmarshalTests(t, []unmarshalCase[SpanExporter]{
		{
			name:    "decode error",
			input:   `"invalid"`,
			wantErr: newErrUnmarshal(&SpanExporter{}),
		},
		{
			name:  "console with nil value",
			input: "console:\n",
			want:  SpanExporter{Console: ConsoleExporter{}},
		},
	})

	runUnmarshalTests(t, []unmarshalCase[LogRecordExporter]{
		{
			name:    "decode error",
			input:   `"invalid"`,
			wantErr: newErrUnmarshal(&LogRecordExporter{}),
		},
		{
			name:  "console with nil value",
			input: "console:\n",
			want:  LogRecordExporter{Console: ConsoleExporter{}},
		},
	})
}

func TestUnmarshalTextMapPropagator(t *testing.T) {
	runUnmarshalTests(t, []unmarshalCase[TextMapPropagator]{
		{
			name:    "decode error",
			input:   `"invalid"`,
			wantErr: newErrUnmarshal(&TextMapPropagator{}),
		},
		{
			name: "all propagators with nil values",
			input: `
b3:
b3multi:
baggage:
jaeger:
ottrace:
tracecontext:
`,
			want: TextMapPropagator{
				B3:           B3Propagator{},
				B3Multi:      B3MultiPropagator{},
				Baggage:      BaggagePropagator{},
				Jaeger:       JaegerPropagator{},
				Ottrace:      OpenTracingPropagator{},
				Tracecontext: TraceContextPropagator{},
			},
		},
	})
}

func TestUnmarshalBatchLogRecordProcessor(t *testing.T) {
	runUnmarshalTests(t, []unmarshalCase[BatchLogRecordProcessor]{
		{
			name:    "missing exporter",
			input:   "schedule_delay: 100\n",
			wantErr: newErrRequired(&BatchLogRecordProcessor{}, "exporter"),
		},
		{
			name:    "decode error",
			input:   "exporter: {}\nschedule_delay: bad\n",
			wantErr: newErrUnmarshal(&BatchLogRecordProcessor{}),
		},
		{
			name:    "negative export_timeout",
			input:   "exporter: {}\nexport_timeout: -1\n",
			wantErr: newErrGreaterOrEqualZero("export_timeout"),
		},
		{
			name:    "non-positive max_export_batch_size",
			input:   "exporter: {}\nmax_export_batch_size: 0\n",
			wantErr: newErrGreaterThanZero("max_export_batch_size"),
		},
		{
			name:    "non-positive max_queue_size",
			input:   "exporter: {}\nmax_queue_size: 0\n",
			wantErr: newErrGreaterThanZero("max_queue_size"),
		},
		{
			name:    "negative schedule_delay",
			input:   "exporter: {}\nschedule_delay: -1\n",
			wantErr: newErrGreaterOrEqualZero("schedule_delay"),
		},
		{
			name: "valid",
			input: `
exporter:
  console:
export_timeout: 0
max_export_batch_size: 10
max_queue_size: 100
schedule_delay: 0
`,
			want: BatchLogRecordProcessor{
				Exporter:           LogRecordExporter{Console: ConsoleExporter{}},
				ExportTimeout:      new(0),
				MaxExportBatchSize: new(10),
				MaxQueueSize:       new(100),
				ScheduleDelay:      new(0),
			},
		},
	})
}

func TestUnmarshalSampler(t *testing.T) {
	t.Run("decode error on non-mapping", func(t *testing.T) {
		var s Sampler
		require.Error(t, yaml.Unmarshal([]byte(`"invalid"`), &s))
	})
	t.Run("decode error on field type mismatch", func(t *testing.T) {
		var s Sampler
		require.Error(t, yaml.Unmarshal([]byte("trace_id_ratio_based: \"bad\"\n"), &s))
	})

	runUnmarshalTests(t, []unmarshalCase[Sampler]{
		{
			name:  "always_on with nil value",
			input: "always_on:\n",
			want:  Sampler{AlwaysOn: AlwaysOnSampler{}},
		},
		{
			name:  "always_off with nil value",
			input: "always_off:\n",
			want:  Sampler{AlwaysOff: AlwaysOffSampler{}},
		},
	})
}

func TestUnmarshalMetricProducer(t *testing.T) {
	t.Run("decode error on non-mapping", func(t *testing.T) {
		var p MetricProducer
		require.Error(t, yaml.Unmarshal([]byte(`"invalid"`), &p))
	})
	t.Run("decode error on field type mismatch", func(t *testing.T) {
		var p MetricProducer
		require.Error(t, yaml.Unmarshal([]byte("opencensus: \"bad\"\n"), &p))
	})

	runUnmarshalTests(t, []unmarshalCase[MetricProducer]{
		{
			name:  "opencensus with nil value",
			input: "opencensus:\n",
			want:  MetricProducer{Opencensus: OpenCensusMetricProducer{}},
		},
		{
			name:  "custom producer stored in additional properties",
			input: "custom:\n  foo: bar\n",
			want: MetricProducer{
				AdditionalProperties: map[string]any{
					"custom": map[string]any{"foo": "bar"},
				},
			},
		},
	})
}

func TestUnmarshalBatchSpanProcessor(t *testing.T) {
	runUnmarshalTests(t, []unmarshalCase[BatchSpanProcessor]{
		{
			name:    "missing exporter",
			input:   "schedule_delay: 100\n",
			wantErr: newErrRequired(&BatchSpanProcessor{}, "exporter"),
		},
		{
			name:    "decode error",
			input:   "exporter: {}\nschedule_delay: bad\n",
			wantErr: newErrUnmarshal(&BatchSpanProcessor{}),
		},
		{
			name:    "negative export_timeout",
			input:   "exporter: {}\nexport_timeout: -1\n",
			wantErr: newErrGreaterOrEqualZero("export_timeout"),
		},
		{
			name:    "non-positive max_export_batch_size",
			input:   "exporter: {}\nmax_export_batch_size: 0\n",
			wantErr: newErrGreaterThanZero("max_export_batch_size"),
		},
		{
			name:    "non-positive max_queue_size",
			input:   "exporter: {}\nmax_queue_size: 0\n",
			wantErr: newErrGreaterThanZero("max_queue_size"),
		},
		{
			name:    "negative schedule_delay",
			input:   "exporter: {}\nschedule_delay: -1\n",
			wantErr: newErrGreaterOrEqualZero("schedule_delay"),
		},
		{
			name: "valid",
			input: `
exporter:
  console:
export_timeout: 500
max_export_batch_size: 10
max_queue_size: 100
schedule_delay: 250
`,
			want: BatchSpanProcessor{
				Exporter:           SpanExporter{Console: ConsoleExporter{}},
				ExportTimeout:      new(500),
				MaxExportBatchSize: new(10),
				MaxQueueSize:       new(100),
				ScheduleDelay:      new(250),
			},
		},
	})
}

func TestUnmarshalPeriodicMetricReader(t *testing.T) {
	runUnmarshalTests(t, []unmarshalCase[PeriodicMetricReader]{
		{
			name:    "missing exporter",
			input:   "interval: 1000\n",
			wantErr: newErrRequired(&PeriodicMetricReader{}, "exporter"),
		},
		{
			name:    "decode error",
			input:   "exporter: {}\ntimeout: bad\n",
			wantErr: newErrUnmarshal(&PeriodicMetricReader{}),
		},
		{
			name:    "negative timeout",
			input:   "exporter: {}\ntimeout: -1\n",
			wantErr: newErrGreaterOrEqualZero("timeout"),
		},
		{
			name:    "negative interval",
			input:   "exporter: {}\ninterval: -1\n",
			wantErr: newErrGreaterOrEqualZero("interval"),
		},
		{
			name: "valid",
			input: `
exporter:
  console:
interval: 1000
timeout: 500
`,
			want: PeriodicMetricReader{
				Exporter: PushMetricExporter{Console: &ConsoleMetricExporter{}},
				Interval: new(1000),
				Timeout:  new(500),
			},
		},
	})
}

func TestUnmarshalCardinalityLimits(t *testing.T) {
	runUnmarshalTests(t, []unmarshalCase[CardinalityLimits]{
		{
			name:    "decode error",
			input:   `"invalid"`,
			wantErr: newErrUnmarshal(&CardinalityLimits{}),
		},
		{
			name:    "non-positive counter",
			input:   "counter: 0\n",
			wantErr: newErrGreaterThanZero("counter"),
		},
		{
			name:    "non-positive default",
			input:   "default: 0\n",
			wantErr: newErrGreaterThanZero("default"),
		},
		{
			name:    "non-positive gauge",
			input:   "gauge: 0\n",
			wantErr: newErrGreaterThanZero("gauge"),
		},
		{
			name:    "non-positive histogram",
			input:   "histogram: 0\n",
			wantErr: newErrGreaterThanZero("histogram"),
		},
		{
			name:    "non-positive observable_counter",
			input:   "observable_counter: 0\n",
			wantErr: newErrGreaterThanZero("observable_counter"),
		},
		{
			name:    "non-positive observable_gauge",
			input:   "observable_gauge: 0\n",
			wantErr: newErrGreaterThanZero("observable_gauge"),
		},
		{
			name:    "non-positive observable_up_down_counter",
			input:   "observable_up_down_counter: 0\n",
			wantErr: newErrGreaterThanZero("observable_up_down_counter"),
		},
		{
			name:    "non-positive up_down_counter",
			input:   "up_down_counter: 0\n",
			wantErr: newErrGreaterThanZero("up_down_counter"),
		},
		{
			name: "valid",
			input: `
counter: 1
default: 2
gauge: 3
histogram: 4
observable_counter: 5
observable_gauge: 6
observable_up_down_counter: 7
up_down_counter: 8
`,
			want: CardinalityLimits{
				Counter:                 new(1),
				Default:                 new(2),
				Gauge:                   new(3),
				Histogram:               new(4),
				ObservableCounter:       new(5),
				ObservableGauge:         new(6),
				ObservableUpDownCounter: new(7),
				UpDownCounter:           new(8),
			},
		},
	})
}

func TestUnmarshalSpanLimits(t *testing.T) {
	runUnmarshalTests(t, []unmarshalCase[SpanLimits]{
		{
			name:    "decode error",
			input:   `"invalid"`,
			wantErr: newErrUnmarshal(&SpanLimits{}),
		},
		{
			name:    "negative attribute_count_limit",
			input:   "attribute_count_limit: -1\n",
			wantErr: newErrGreaterOrEqualZero("attribute_count_limit"),
		},
		{
			name:    "negative attribute_value_length_limit",
			input:   "attribute_value_length_limit: -1\n",
			wantErr: newErrGreaterOrEqualZero("attribute_value_length_limit"),
		},
		{
			name:    "negative event_attribute_count_limit",
			input:   "event_attribute_count_limit: -1\n",
			wantErr: newErrGreaterOrEqualZero("event_attribute_count_limit"),
		},
		{
			name:    "negative event_count_limit",
			input:   "event_count_limit: -1\n",
			wantErr: newErrGreaterOrEqualZero("event_count_limit"),
		},
		{
			name:    "negative link_attribute_count_limit",
			input:   "link_attribute_count_limit: -1\n",
			wantErr: newErrGreaterOrEqualZero("link_attribute_count_limit"),
		},
		{
			name:    "negative link_count_limit",
			input:   "link_count_limit: -1\n",
			wantErr: newErrGreaterOrEqualZero("link_count_limit"),
		},
		{
			name: "valid",
			input: `
attribute_count_limit: 0
attribute_value_length_limit: 1
event_attribute_count_limit: 2
event_count_limit: 3
link_attribute_count_limit: 4
link_count_limit: 5
`,
			want: SpanLimits{
				AttributeCountLimit:       new(0),
				AttributeValueLengthLimit: new(1),
				EventAttributeCountLimit:  new(2),
				EventCountLimit:           new(3),
				LinkAttributeCountLimit:   new(4),
				LinkCountLimit:            new(5),
			},
		},
	})
}

func TestUnmarshalOTLPExporters(t *testing.T) {
	runUnmarshalTests(t, []unmarshalCase[OTLPHttpMetricExporter]{
		{
			name:    "missing endpoint",
			input:   "timeout: 100\n",
			wantErr: newErrRequired(&OTLPHttpMetricExporter{}, "endpoint"),
		},
		{
			name:    "decode error",
			input:   "endpoint: http://localhost:4318\ntimeout: bad\n",
			wantErr: newErrUnmarshal(&OTLPHttpMetricExporter{}),
		},
		{
			name:    "negative timeout",
			input:   "endpoint: http://localhost:4318\ntimeout: -1\n",
			wantErr: newErrGreaterOrEqualZero("timeout"),
		},
		{
			name:  "valid",
			input: "endpoint: http://localhost:4318\ntimeout: 1000\n",
			want: OTLPHttpMetricExporter{
				Endpoint: new("http://localhost:4318"),
				Timeout:  new(1000),
			},
		},
	})

	runUnmarshalTests(t, []unmarshalCase[OTLPGrpcMetricExporter]{
		{
			name:    "missing endpoint",
			input:   "timeout: 100\n",
			wantErr: newErrRequired(&OTLPGrpcMetricExporter{}, "endpoint"),
		},
		{
			name:    "decode error",
			input:   "endpoint: http://localhost:4317\ntimeout: bad\n",
			wantErr: newErrUnmarshal(&OTLPGrpcMetricExporter{}),
		},
		{
			name:    "negative timeout",
			input:   "endpoint: http://localhost:4317\ntimeout: -1\n",
			wantErr: newErrGreaterOrEqualZero("timeout"),
		},
		{
			name:  "valid",
			input: "endpoint: http://localhost:4317\ntimeout: 1000\n",
			want: OTLPGrpcMetricExporter{
				Endpoint: new("http://localhost:4317"),
				Timeout:  new(1000),
			},
		},
	})

	runUnmarshalTests(t, []unmarshalCase[OTLPHttpExporter]{
		{
			name:    "missing endpoint",
			input:   "timeout: 100\n",
			wantErr: newErrRequired(&OTLPHttpExporter{}, "endpoint"),
		},
		{
			name:    "decode error",
			input:   "endpoint: http://localhost:4318\ntimeout: bad\n",
			wantErr: newErrUnmarshal(&OTLPHttpExporter{}),
		},
		{
			name:    "negative timeout",
			input:   "endpoint: http://localhost:4318\ntimeout: -1\n",
			wantErr: newErrGreaterOrEqualZero("timeout"),
		},
		{
			name:  "valid",
			input: "endpoint: http://localhost:4318\ntimeout: 1000\n",
			want: OTLPHttpExporter{
				Endpoint: new("http://localhost:4318"),
				Timeout:  new(1000),
			},
		},
	})

	runUnmarshalTests(t, []unmarshalCase[OTLPGrpcExporter]{
		{
			name:    "missing endpoint",
			input:   "timeout: 100\n",
			wantErr: newErrRequired(&OTLPGrpcExporter{}, "endpoint"),
		},
		{
			name:    "decode error",
			input:   "endpoint: http://localhost:4317\ntimeout: bad\n",
			wantErr: newErrUnmarshal(&OTLPGrpcExporter{}),
		},
		{
			name:    "negative timeout",
			input:   "endpoint: http://localhost:4317\ntimeout: -1\n",
			wantErr: newErrGreaterOrEqualZero("timeout"),
		},
		{
			name:  "valid",
			input: "endpoint: http://localhost:4317\ntimeout: 1000\n",
			want: OTLPGrpcExporter{
				Endpoint: new("http://localhost:4317"),
				Timeout:  new(1000),
			},
		},
	})
}

func TestUnmarshalAttributeTypeAndNameValue(t *testing.T) {
	runUnmarshalTests(t, []unmarshalCase[AttributeType]{
		{
			name:    "decode error",
			input:   "[1, 2]\n",
			wantErr: newErrUnmarshal(new(AttributeType)),
		},
		{
			name:    "invalid attribute type",
			input:   "not_a_type\n",
			wantErr: newErrInvalid(""),
		},
		{
			name:  "valid string type",
			input: "string\n",
			want:  AttributeTypeString,
		},
		{
			name:  "valid double_array type",
			input: "double_array\n",
			want:  AttributeTypeDoubleArray,
		},
	})

	runUnmarshalTests(t, []unmarshalCase[AttributeNameValue]{
		{
			name:    "missing name",
			input:   "value: hello\n",
			wantErr: newErrRequired(&AttributeNameValue{}, "name"),
		},
		{
			name:    "missing value",
			input:   "name: key\n",
			wantErr: newErrRequired(&AttributeNameValue{}, "value"),
		},
		{
			name:    "decode error",
			input:   "name: [bad]\nvalue: 1\n",
			wantErr: newErrUnmarshal(&AttributeNameValue{}),
		},
		{
			name:  "double coerces int to float64",
			input: "name: score\nvalue: 42\ntype: double\n",
			want: AttributeNameValue{
				Name:  "score",
				Value: float64(42),
				Type:  new(AttributeTypeDouble),
			},
		},
		{
			name:  "double_array coerces ints and preserves floats",
			input: "name: scores\nvalue: [1, 2.5, 3]\ntype: double_array\n",
			want: AttributeNameValue{
				Name:  "scores",
				Value: []any{float64(1), float64(2.5), float64(3)},
				Type:  new(AttributeTypeDoubleArray),
			},
		},
	})
}

func TestUnmarshalSimpleProcessorsAndPairs(t *testing.T) {
	runUnmarshalTests(t, []unmarshalCase[SimpleLogRecordProcessor]{
		{
			name:    "missing exporter",
			input:   "{}\n",
			wantErr: newErrRequired(&SimpleLogRecordProcessor{}, "exporter"),
		},
		{
			name:    "decode error",
			input:   "exporter: \"bad\"\n",
			wantErr: newErrUnmarshal(&SimpleLogRecordProcessor{}),
		},
		{
			name:  "valid",
			input: "exporter:\n  console:\n",
			want:  SimpleLogRecordProcessor{Exporter: LogRecordExporter{Console: ConsoleExporter{}}},
		},
	})

	runUnmarshalTests(t, []unmarshalCase[SimpleSpanProcessor]{
		{
			name:    "missing exporter",
			input:   "{}\n",
			wantErr: newErrRequired(&SimpleSpanProcessor{}, "exporter"),
		},
		{
			name:    "decode error",
			input:   "exporter: \"bad\"\n",
			wantErr: newErrUnmarshal(&SimpleSpanProcessor{}),
		},
		{
			name:  "valid",
			input: "exporter:\n  console:\n",
			want:  SimpleSpanProcessor{Exporter: SpanExporter{Console: ConsoleExporter{}}},
		},
	})

	runUnmarshalTests(t, []unmarshalCase[NameStringValuePair]{
		{
			name:    "missing name",
			input:   "value: v\n",
			wantErr: newErrRequired(&NameStringValuePair{}, "name"),
		},
		{
			name:    "missing value",
			input:   "name: k\n",
			wantErr: newErrRequired(&NameStringValuePair{}, "value"),
		},
		{
			name:    "decode error",
			input:   "name: [bad]\nvalue: v\n",
			wantErr: newErrUnmarshal(&NameStringValuePair{}),
		},
		{
			name:  "valid",
			input: "name: Authorization\nvalue: Bearer tok\n",
			want:  NameStringValuePair{Name: "Authorization", Value: new("Bearer tok")},
		},
	})

	runUnmarshalTests(t, []unmarshalCase[ExperimentalPeerServiceMapping]{
		{
			name:    "missing peer",
			input:   "service: svc\n",
			wantErr: newErrRequired(&ExperimentalPeerServiceMapping{}, "peer"),
		},
		{
			name:    "missing service",
			input:   "peer: p\n",
			wantErr: newErrRequired(&ExperimentalPeerServiceMapping{}, "service"),
		},
		{
			name:    "decode error",
			input:   "peer: [bad]\nservice: svc\n",
			wantErr: newErrUnmarshal(&ExperimentalPeerServiceMapping{}),
		},
		{
			name:  "valid",
			input: "peer: db.internal\nservice: orders-db\n",
			want:  ExperimentalPeerServiceMapping{Peer: "db.internal", Service: "orders-db"},
		},
	})
}

func TestUnmarshalEnumsAndPullMetricReader(t *testing.T) {
	runUnmarshalTests(t, []unmarshalCase[InstrumentType]{
		{
			name:    "decode error",
			input:   "[1]\n",
			wantErr: newErrUnmarshal(new(InstrumentType)),
		},
		{
			name:    "invalid instrument type",
			input:   "unknown\n",
			wantErr: newErrInvalid(""),
		},
		{
			name:  "valid counter",
			input: "counter\n",
			want:  InstrumentTypeCounter,
		},
		{
			name:  "valid histogram",
			input: "histogram\n",
			want:  InstrumentTypeHistogram,
		},
	})

	runUnmarshalTests(t, []unmarshalCase[ExporterDefaultHistogramAggregation]{
		{
			name:    "decode error",
			input:   "[1]\n",
			wantErr: newErrUnmarshal(new(ExporterDefaultHistogramAggregation)),
		},
		{
			name:    "invalid aggregation",
			input:   "unknown\n",
			wantErr: newErrInvalid(""),
		},
		{
			name:  "valid explicit bucket histogram",
			input: "explicit_bucket_histogram\n",
			want:  ExporterDefaultHistogramAggregationExplicitBucketHistogram,
		},
		{
			name:  "valid base2 exponential bucket histogram",
			input: "base2_exponential_bucket_histogram\n",
			want:  ExporterDefaultHistogramAggregationBase2ExponentialBucketHistogram,
		},
	})

	runUnmarshalTests(t, []unmarshalCase[PullMetricReader]{
		{
			name:    "missing exporter",
			input:   "{}\n",
			wantErr: newErrRequired(&PullMetricReader{}, "exporter"),
		},
		{
			name:    "decode error",
			input:   "exporter: \"bad\"\n",
			wantErr: newErrUnmarshal(&PullMetricReader{}),
		},
		{
			name:  "valid",
			input: "exporter: {}\n",
			want:  PullMetricReader{Exporter: PullMetricExporter{}},
		},
	})
}

func TestErrorTypes(t *testing.T) {
	otherErr := errors.New("other")

	boundErr := newErrGreaterOrEqualZero("timeout")
	assert.Equal(t, "field timeout: must be >= 0", boundErr.Error())
	require.NotErrorIs(t, boundErr, otherErr)
	require.NotErrorIs(t, boundErr, newErrGreaterThanZero("timeout"))

	reqErr := newErrRequired(&SpanLimits{}, "exporter")
	assert.Contains(t, reqErr.Error(), "field exporter")
	require.NotErrorIs(t, reqErr, otherErr)
	require.NotErrorIs(t, reqErr, newErrRequired(&SpanLimits{}, "other"))

	unmarshalErr := newErrUnmarshal(&SpanLimits{})
	assert.Contains(t, unmarshalErr.Error(), "unmarshal error")
	require.NotErrorIs(t, unmarshalErr, otherErr)
	require.NotErrorIs(t, unmarshalErr, newErrUnmarshal(&CardinalityLimits{}))

	invErr := newErrInvalid("bad value")
	assert.Equal(t, "invalid config: bad value", invErr.Error())
	require.NotErrorIs(t, invErr, otherErr)
}
