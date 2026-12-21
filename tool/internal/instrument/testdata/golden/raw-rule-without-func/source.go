// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

type service struct{}

type emptyNameError struct{}

func (emptyNameError) Error() string { return "empty name" }

func open(name string) error {
	if name == "" {
		return emptyNameError{}
	}
	return nil
}

func (s *service) count() (int, error) {
	return 0, nil
}

func size() (error, int) {
	return nil, 0
}

func main() {
	run := func() (err error) {
		check := func() error {
			return nil
		}
		return check()
	}
	_ = run()
	_ = open("x")
	_, _ = (&service{}).count()
	_, _ = size()
	_ = handler()
	_ = noop()
}

var handler = func() error {
	return nil
}

var noop = func() int {
	return 0
}
