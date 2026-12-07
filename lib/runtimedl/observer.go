package runtimedl

import "context"

type byteObserverKey struct{}

// WithByteObserver observes payload bytes actually returned by Body.Read,
// including reads in failed attempts. Nested observers each see the same reads.
// It does not change download progress, retry accounting, or cached-hit behavior.
func WithByteObserver(ctx context.Context, observe func(int64)) context.Context {
	if observe == nil {
		return ctx
	}
	if parent := byteObserver(ctx); parent != nil {
		return context.WithValue(ctx, byteObserverKey{}, func(n int64) { parent(n); observe(n) })
	}
	return context.WithValue(ctx, byteObserverKey{}, observe)
}

func byteObserver(ctx context.Context) func(int64) {
	observe, _ := ctx.Value(byteObserverKey{}).(func(int64))
	return observe
}
