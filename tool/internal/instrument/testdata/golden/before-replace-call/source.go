// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

func Replaced(a int) (int, error) { return a, nil }

func ReplacedBeforeOnly(a int) (n int, err error) { return a, nil }

func ReplacedInHelper() string { return "target" }

func SkippedOnly() int { return 1 }

func main() {}
