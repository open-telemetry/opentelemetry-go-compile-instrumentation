// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package lib

import "context"

// Option stands in for the option type of a third-party package.
type Option string

// Client keeps the options that New is given.
type Client struct{ Opts []Option }

// New takes options only.
func New(opts ...Option) *Client { return &Client{Opts: opts} }

// Request and Response stand in for the generic types of an RPC package.
type (
	Request[T any]  struct{ Msg T }
	Response[T any] struct{ Msg T }
)

// Handler is what NewHandler builds.
type Handler struct{}

// NewHandler has type parameters, fixed parameters, and options.
func NewHandler[Req, Res any](
	name string,
	fn func(context.Context, *Request[Req]) (*Response[Res], error),
	opts ...Option,
) *Handler {
	return &Handler{}
}

// Register returns no result.
func Register(name string, opts ...Option) {}

// Dial returns two results.
func Dial(addr string, opts ...Option) (*Client, error) { return New(opts...), nil }
