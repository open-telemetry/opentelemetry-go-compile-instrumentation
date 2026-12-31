// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

func GenericFuncAfterOnly[T any](p1 T, p2 int) (T, error) {
	return p1, nil
}

type GenStruct[T any] struct {
	value T
}

func (g *GenStruct[T]) GenericMethodAfterOnly(p1 string) (T, error) {
	return g.value, nil
}
