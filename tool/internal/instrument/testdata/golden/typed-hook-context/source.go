// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

type state struct{ n int }

type result int

type server struct{}

func (s server) Handle(st state, _ string, opts ...int) (res result, _ error) {
	return result(st.n), nil
}

func (s *server) Skip(st *state) result { return result(st.n) }
