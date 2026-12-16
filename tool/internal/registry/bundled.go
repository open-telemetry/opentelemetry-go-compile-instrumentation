// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package registry

import (
	"encoding/json"
	"strings"
	"time"

	"go.opentelemetry.io/otelc/tool/data"
	"go.opentelemetry.io/otelc/tool/ex"
)

func loadBundledMeta() (BundledMeta, time.Time, error) {
	return parseBundledMeta(data.GetBundledRegistryMeta())
}

func parseBundledMeta(raw []byte) (BundledMeta, time.Time, error) {
	var meta BundledMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		return BundledMeta{}, time.Time{}, ex.Wrapf(err, "decoding bundled registry metadata")
	}
	rawTS := strings.TrimSpace(meta.BundledTrustTimestamp)
	if rawTS == "" {
		return BundledMeta{}, time.Time{}, ex.New("bundled_trust_timestamp is empty")
	}
	ts, err := time.Parse(time.RFC3339Nano, rawTS)
	if err != nil {
		return BundledMeta{}, time.Time{}, ex.Wrapf(err, "parsing bundled_trust_timestamp %q", rawTS)
	}
	return meta, ts, nil
}

func loadBundledInstrumentations(otelcVersion, projectGoVersion string) ([]Instrumentation, []string, error) {
	reg, err := ParseReleaseRegistry(data.GetBundledRegistryJSON(), "")
	if err != nil {
		return nil, nil, ex.Wrapf(err, "parsing bundled registry snapshot")
	}
	valid, warnings := filterValidInstrumentations(reg.Instrumentations, "bundled")
	compat := FilterCompatibleInstrumentations(valid, otelcVersion, projectGoVersion)
	return withRepository(compat, BundledContribRepoName), warnings, nil
}
