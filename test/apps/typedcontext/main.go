// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"fmt"
	"sync"
)

func PanicAfterSetParam(n int) int { return n }

func ReassignParam(n int) int {
	n = 7
	return n
}

func SetResult(n int) (int, error) { return n, nil }

func SkipSetResult(n int) int { return n }

func Recurse(n int) int {
	if n == 0 {
		return 0
	}
	return Recurse(n-1) + 1
}

func HelperInlined(n int) int { return n }

func HelperNoinline(n int) int { return n }

func PanicTarget(int) int { panic("target panic") }

func AfterOnlyName() string { return "" }

func GenericAfterOnlyName[T any](v T) (T, string) { return v, "" }

type Box[T any] struct{ Value T }

func (b *Box[T]) AfterOnlyMethodName() string { return "" }

func Concurrent(n int) int { return n }

func RetsReady(n int) int { return n }

func PanicAfterSetResult(n int) int { return n }

func ClearError(n int) (int, error) { return n, errors.New("boom") }

func VariadicSum(prefix int, nums ...int) int {
	sum := prefix
	for _, n := range nums {
		sum += n
	}
	return sum
}

type Counter struct{ Base int }

func (c Counter) Add(n int) int { return c.Base + n }

func recoverPanicTarget() (recovered any) {
	defer func() { recovered = recover() }()
	PanicTarget(1)
	return nil
}

func concurrentResultsOK() bool {
	const workers = 64
	var wg sync.WaitGroup
	results := make([]int, workers)
	for i := range workers {
		wg.Go(func() { results[i] = Concurrent(i) })
	}
	wg.Wait()
	for i, got := range results {
		if got != (i+1)*2 {
			return false
		}
	}
	return true
}

func main() {
	result, err := SetResult(1)
	fmt.Println("PanicAfterSetParam:", PanicAfterSetParam(1))
	fmt.Println("ReassignParam:", ReassignParam(1))
	fmt.Println("SetResult:", result, err)
	fmt.Println("SkipSetResult:", SkipSetResult(1))
	fmt.Println("Recurse:", Recurse(3))
	fmt.Println("HelperInlined:", HelperInlined(1))
	fmt.Println("HelperNoinline:", HelperNoinline(1))
	fmt.Println("PanicTarget recovered:", recoverPanicTarget())
	fmt.Println("AfterOnlyName:", AfterOnlyName())
	_, genericName := GenericAfterOnlyName(1)
	fmt.Println("GenericAfterOnlyName:", genericName)
	fmt.Println("GenericAfterOnlyMethodName:", (&Box[int]{Value: 1}).AfterOnlyMethodName())
	fmt.Println("Concurrent:", concurrentResultsOK())
	_ = RetsReady(13)
	fmt.Println("PanicAfterSetResult:", PanicAfterSetResult(1))
	clearVal, clearErr := ClearError(5)
	fmt.Println("ClearError:", clearVal, clearErr)
	fmt.Println("VariadicSum:", VariadicSum(1, 2, 3))
	fmt.Println("MethodRecv:", Counter{Base: 10}.Add(5))
}
