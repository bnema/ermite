// SPDX-License-Identifier: AGPL-3.0-or-later

package httpauth

import (
	"context"
	"sync"
	"time"
)

// Kind separates header credentials from session cookies.
type Kind uint8

const (
	Token Kind = iota
	Session
)

type resolutionKey struct{ kind Kind }
type resolution[T any] struct {
	secret string
	value  T
	err    error
}

// WithResolution records a check without installing a caller principal.
func WithResolution[T any](ctx context.Context, kind Kind, secret string, value T, err error) context.Context {
	return context.WithValue(ctx, resolutionKey{kind}, resolution[T]{secret, value, err})
}

// Resolve reuses a check only for the same kind and secret.
func Resolve[T any](ctx context.Context, kind Kind, secret string, check func(context.Context, string) (T, error)) (T, error) {
	if value, err, ok := Cached[T](ctx, kind, secret); ok {
		return value, err
	}
	return check(ctx, secret)
}

// Cached returns the result for the exact credential, if it was checked.
func Cached[T any](ctx context.Context, kind Kind, secret string) (value T, err error, ok bool) {
	if r, found := ctx.Value(resolutionKey{kind}).(resolution[T]); found && r.secret == secret {
		return r.value, r.err, true
	}
	return value, nil, false
}

type failureKey struct{}

// WithFailureRecorder lets the middleware and adapters share one accounting decision.
func WithFailureRecorder(ctx context.Context, fail func(context.Context)) context.Context {
	var once sync.Once
	return context.WithValue(ctx, failureKey{}, func(ctx context.Context) { once.Do(func() { fail(ctx) }) })
}

// RecordFailure records at most one failed credential per incoming request.
// Direct adapter callers without middleware keep their existing accounting.
func RecordFailure(ctx context.Context, fail func()) {
	if once, ok := ctx.Value(failureKey{}).(func(context.Context)); ok {
		once(ctx)
	} else {
		fail()
	}
}

type blockKey struct{}
type blockCheck struct {
	addr    string
	blocked bool
	wait    time.Duration
}

// WithBlockCheck preserves the decision made before this request's failure
// was recorded, so the attempt that reaches the threshold is not blocked.
func WithBlockCheck(ctx context.Context, addr string, blocked bool, wait time.Duration) context.Context {
	return context.WithValue(ctx, blockKey{}, blockCheck{addr, blocked, wait})
}

// Blocked returns the pre-authentication decision for this client, if any.
func Blocked(ctx context.Context, addr string, check func(context.Context, string) (bool, time.Duration)) (bool, time.Duration) {
	if b, ok := ctx.Value(blockKey{}).(blockCheck); ok && b.addr == addr {
		return b.blocked, b.wait
	}
	return check(ctx, addr)
}
