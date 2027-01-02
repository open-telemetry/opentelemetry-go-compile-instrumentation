// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"flag"
	"fmt"
	"testing"
)

var checkAllocs = flag.Bool("check-allocs", false, "check the allocations of each target and exit")

const (
	maxUnusedContextAllocs = 0
	maxContextAllocs       = 1
)

var unusedContextCalls = []struct {
	name string
	call func() int
}{
	{"Before0", Before0},
	{"After0", After0},
	{"Both0", Both0},
	{"Before3", func() int { return Before3(1, 2, 3) }},
	{"After3", func() int { return After3(1, 2, 3) }},
	{"Both3", func() int { return Both3(1, 2, 3) }},
	{"Before6", func() int { return Before6(1, 2, 3, 4, 5, 6) }},
	{"After6", func() int { return After6(1, 2, 3, 4, 5, 6) }},
	{"Both6", func() int { return Both6(1, 2, 3, 4, 5, 6) }},
}

func allocsOverBudget() []string {
	var failures []string
	check := func(name string, call func() int, budget float64) {
		if allocs := testing.AllocsPerRun(100, func() { sink = call() }); allocs > budget {
			failures = append(failures, fmt.Sprintf("%s: %v allocs/op, want <= %v", name, allocs, budget))
		}
	}
	for _, target := range unusedContextCalls {
		check(target.name, target.call, maxUnusedContextAllocs)
	}
	for _, shape := range shapes {
		check(shape.name, shape.call, maxContextAllocs)
	}
	return failures
}
