// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package instrument

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/util"
)

// OtelcIdentity identifies this executable in the Go build cache and the
// export memo. Hash the file so local changes, replacements and custom build
// IDs cannot cause different executables to share an identity.
func OtelcIdentity(resolveExecutable func() (string, error)) (string, error) {
	path, err := resolveExecutable()
	if err != nil {
		return "", ex.Wrapf(err, "finding the otelc executable")
	}
	return executableIdentity(path, util.Version, util.CommitHash)
}

func executableIdentity(path, version, commit string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", ex.Wrapf(err, "opening the otelc executable for hashing")
	}
	defer file.Close()

	hash := sha256.New()
	if _, err = io.Copy(hash, file); err != nil {
		return "", ex.Wrapf(err, "hashing the otelc executable")
	}
	if commit != "" && commit != "unknown" {
		version += "-" + commit
	}
	const digestBytes = 16
	return version + "-bin." + hex.EncodeToString(hash.Sum(nil)[:digestBytes]), nil
}
