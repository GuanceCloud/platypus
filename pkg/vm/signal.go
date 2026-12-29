// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package vm

import "context"

// ContextSignal adapts a context.Context to both runtime.Signal and
// runtimev2.Signal without spawning goroutines, timers, or eagerly allocating
// a cancel channel via ctx.Done().
//
// Because the wrapped context is the sole cancellation source, ContextSignal
// also implements RequestContext() so blocking I/O builtins can cancel
// directly on ctx.Done() without polling tickers.
//
// If ctx is nil or non-cancellable (e.g. context.Background()), ExitSignal()
// always returns false. Callers on hot paths with no cancellation control may
// pass a nil Signal instead.
type ContextSignal struct {
	ctx context.Context
}

// NewContextSignal returns a lightweight Signal backed by ctx.
func NewContextSignal(ctx context.Context) ContextSignal {
	return ContextSignal{ctx: ctx}
}

// ExitSignal reports whether the underlying context has been cancelled.
func (s ContextSignal) ExitSignal() bool {
	return s.ctx != nil && s.ctx.Err() != nil
}

// Context returns the underlying context, or nil if unset.
func (s ContextSignal) Context() context.Context {
	return s.ctx
}

// RequestContext returns a context that completely covers this Signal's
// cancellation conditions for blocking I/O builtins.
func (s ContextSignal) RequestContext() (context.Context, context.CancelFunc) {
	if s.ctx == nil {
		return context.Background(), noopCancel
	}
	return s.ctx, noopCancel
}

func noopCancel() {}
