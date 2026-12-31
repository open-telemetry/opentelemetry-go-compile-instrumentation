// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

type server struct{ name string }

func new(name string) *server { return &server{name: name} }

func Start(name string, port int) (*server, error) { return new(name), nil }

func main() {}
