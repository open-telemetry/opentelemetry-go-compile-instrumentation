// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import "testing"

func TestTargets(t *testing.T) {
	for _, got := range []int{Before0(), After0(), Both0()} {
		if got != 1 {
			t.Fatalf("zero params: got %d", got)
		}
	}
	for _, got := range []int{Before3(1, 2, 3), After3(1, 2, 3), Both3(1, 2, 3)} {
		if got != 6 {
			t.Fatalf("three params: got %d", got)
		}
	}
	for _, got := range []int{Before6(1, 2, 3, 4, 5, 6), After6(1, 2, 3, 4, 5, 6), Both6(1, 2, 3, 4, 5, 6)} {
		if got != 21 {
			t.Fatalf("six params: got %d", got)
		}
	}
}

func TestAllocsWithinBudget(t *testing.T) {
	for _, failure := range allocsOverBudget() {
		t.Error(failure)
	}
}

func TestShapes(t *testing.T) {
	wantByArity := map[string]int{
		"N0R0": 1, "N0R2": 2,
		"N3R0": 7, "N3R2": 8,
		"N6R0": 22, "N6R2": 23,
	}
	for _, shape := range shapes {
		want, ok := wantByArity[shape.name[2:]]
		if !ok {
			t.Fatalf("%s: unknown arity suffix", shape.name)
		}
		sink = 0
		if got := shape.call(); got != want {
			t.Errorf("%s: got %d, want %d", shape.name, got, want)
		}
	}
}
